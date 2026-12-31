//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
)

// patchClusterOnce sends one edit against the version the caller checked.
// Only a rejected PATCH may return a conflict for a fresh attempt. On an
// uncertain reply read back once and let the caller check the intended effect.
func patchClusterOnce(ctx context.Context, c client.Client, before, edited *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
	key := client.ObjectKeyFromObject(before)
	if before.UID == "" || before.UID != edited.UID || before.ResourceVersion == "" || before.DeletionTimestamp != nil || client.ObjectKeyFromObject(edited) != key {
		return nil, fmt.Errorf("missing live cluster identity for %s", key)
	}
	err := c.Patch(ctx, edited, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return nil, err
	}
	if err != nil {
		edited = &api.OpenBaoCluster{}
		if readErr := c.Get(ctx, key, edited); readErr != nil {
			return nil, fmt.Errorf("cannot determine delivery to %s after %v: %v", key, err, readErr)
		}
	}
	if edited.UID != before.UID || edited.DeletionTimestamp != nil {
		return nil, fmt.Errorf("lost cluster %s UID %s after edit", key, before.UID)
	}
	return edited, nil
}

func TestE2EFixtureClusterEdit(t *testing.T) {
	before := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "original", ResourceVersion: "18", Generation: 2}}
	before.Spec.Replicas = 1
	applied := before.DeepCopy()
	applied.Generation, applied.Spec.Replicas = 3, 3
	replaced := applied.DeepCopy()
	replaced.UID = "replacement-cluster"
	conflict := apierrors.NewConflict(core.Resource("clusters"), before.Name, errors.New("changed"))
	lost := errors.New("connection lost")
	for _, tc := range []struct {
		name              string
		patchErr, readErr error
		read, want        *api.OpenBaoCluster
		wantReads         int
		retry             bool
	}{
		{"applied", nil, nil, nil, applied, 0, false},
		{"conflict", conflict, nil, nil, nil, 0, true},
		{"lost reply", lost, nil, applied, applied, 1, false},
		{"uncommitted", lost, nil, before, before, 1, false},
		{"replaced", lost, nil, replaced, nil, 1, false},
		{"unresolved read", lost, conflict, nil, nil, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := before.DeepCopy()
			edited.Spec.Replicas = 3
			writes, reads := 0, 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
					writes++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					require.JSONEq(t, `{"metadata":{"resourceVersion":"18"},"spec":{"replicas":3}}`, string(data))
					obj.SetGeneration(3)
					return tc.patchErr
				},
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					reads++
					require.Equal(t, client.ObjectKeyFromObject(before), key)
					if tc.read != nil {
						tc.read.DeepCopyInto(obj.(*api.OpenBaoCluster))
					}
					return tc.readErr
				},
			}).Build()
			got, err := patchClusterOnce(t.Context(), c, before, edited)
			require.Equal(t, 1, writes)
			require.Equal(t, tc.wantReads, reads)
			require.Equal(t, tc.retry, apierrors.IsConflict(err))
			require.Equal(t, tc.want == nil, err != nil)
			require.Equal(t, tc.want, got)
		})
	}
}

// Each watch enforces its own event types and identities. None can recover
// missing history by listing the current objects again.
func nextWatchEvent(ctx context.Context, stream watch.Interface) (watch.Event, error) {
	for {
		select {
		case <-ctx.Done():
			return watch.Event{}, ctx.Err()
		case event, ok := <-stream.ResultChan():
			if !ok {
				return watch.Event{}, errors.New("watch closed")
			}
			switch event.Type {
			case watch.Bookmark:
				continue
			case watch.Error:
				return watch.Event{}, apierrors.FromObject(event.Object)
			}
			return event, nil
		}
	}
}

// objectHistory watches one existing object. A caller advances it to a
// fresh read of that same object. Resource versions are opaque and are
// never compared across resources.
type objectHistory[T client.Object] struct {
	stream  watch.Interface
	key     client.ObjectKey
	uid     types.UID
	version string
	err     error
}

// watchObject reserves the interval before the caller changes any inputs.
func watchObject[T client.Object](ctx context.Context, c client.WithWatch, initial T, list client.ObjectList) (*objectHistory[T], error) {
	key := client.ObjectKeyFromObject(initial)
	rv := initial.GetResourceVersion()
	if initial.GetUID() == "" || rv == "" || rv == "0" || initial.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("cannot watch %s without a live UID and resource version", key)
	}
	stream, err := c.Watch(ctx, list, client.InNamespace(key.Namespace), client.MatchingFields{"metadata.name": key.Name}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: rv}})
	if err != nil {
		return nil, fmt.Errorf("watch %s: %w", key, err)
	}
	return &objectHistory[T]{stream: stream, key: key, uid: initial.GetUID(), version: rv}, nil
}

func (h *objectHistory[T]) stopWatching() { h.stream.Stop() }

// readThrough gets the object and drains its watch to that exact version.
// A failed GET leaves the cursor intact. A failed watch stays failed.
func (h *objectHistory[T]) readThrough(ctx context.Context, c client.Reader, current T, observe func(T) error) error {
	if h.err != nil {
		return h.err
	}
	if err := c.Get(ctx, h.key, current); err != nil {
		return err
	}
	return h.through(ctx, current, observe)
}

// through visits each update once through the supplied uncached read.
// A gap or a violation cannot be repaired by a later successful read.
func (h *objectHistory[T]) through(ctx context.Context, current T, observe func(T) error) error {
	if h.err == nil && !h.live(current) {
		h.err = fmt.Errorf("lost identity of %s", h.key)
	}
	wait, cancel := context.WithTimeout(ctx, framework.DefaultWaitTimeout)
	defer cancel()
	return h.until(wait, func() bool { return h.version == current.GetResourceVersion() }, observe)
}

func (h *objectHistory[T]) live(obj T) bool {
	return obj.GetUID() == h.uid && client.ObjectKeyFromObject(obj) == h.key && obj.GetDeletionTimestamp() == nil && obj.GetResourceVersion() != ""
}

// until stops on the first event that establishes the required boundary.
// The caller can take a live read before processing the next queued update.
func (h *objectHistory[T]) until(ctx context.Context, done func() bool, observe func(T) error) error {
	if h.err == nil {
		h.err = h.advance(ctx, done, observe)
	}
	return h.err
}

func (h *objectHistory[T]) advance(wait context.Context, done func() bool, observe func(T) error) error {
	for !done() {
		event, err := nextWatchEvent(wait, h.stream)
		if err != nil {
			return fmt.Errorf("watch of %s after %s: %w", h.key, h.version, err)
		}
		obj, ok := event.Object.(T)
		if !ok || event.Type != watch.Modified || !h.live(obj) {
			return fmt.Errorf("unexpected %s of %T while watching %s", event.Type, event.Object, h.key)
		}
		if err := observe(obj); err != nil {
			return fmt.Errorf("%s at %s: %w", h.key, obj.GetResourceVersion(), err)
		}
		h.version = obj.GetResourceVersion()
	}
	return nil
}
func TestE2EFixtureSnapshotWithdrawal(t *testing.T) {
	for _, changed := range []bool{false, true} {
		start := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "voters", Namespace: "tenant", UID: "pool", ResourceVersion: "before", Generation: 8}}
		held, released := int32(3), int32(0)
		start.Spec.UpdateStrategy = apps.StatefulSetUpdateStrategy{Type: apps.RollingUpdateStatefulSetStrategyType, RollingUpdate: &apps.RollingUpdateStatefulSetStrategy{Partition: &held}}
		start.Spec.Template.Spec.Containers = []core.Container{{Name: "bao", Image: "previous"}}
		end := start.DeepCopy()
		end.Generation++
		end.ResourceVersion = "again"
		end.Spec.UpdateStrategy.RollingUpdate.Partition = &released
		stream := watch.NewRaceFreeFake()
		r := snapshotRecovery{serving: start}
		h := objectHistory[*apps.StatefulSet]{stream: stream, key: client.ObjectKeyFromObject(start), uid: start.UID, version: start.ResourceVersion}
		if changed {
			middle := end.DeepCopy()
			middle.Spec.Template.Spec.Containers[0].Image = "proposed"
			middle.ResourceVersion = "transient-template"
			stream.Modify(middle)
			end.Generation++
		}
		stream.Modify(end)
		stream.Stop()
		err := h.through(t.Context(), end, r.checkOriginalTemplate)
		if changed {
			require.ErrorContains(t, err, "serving template changed")
		} else {
			require.NoError(t, err)
		}
	}
}

const watchExpired = "expired"

func TestE2EFixtureObjectHistory(t *testing.T) {
	const failedRead = "read failed"
	for _, name := range []string{"through read only", failedRead, "temporary violation", "closed", watchExpired, "replaced", "deleted", "wrong kind", "wrong key", "canceled"} {
		t.Run(name, func(t *testing.T) {
			start := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "tenant", UID: "original", ResourceVersion: "before"}}
			middle := start.DeepCopy()
			middle.ResourceVersion = "middle"
			end := start.DeepCopy()
			end.ResourceVersion = "after"
			stream := watch.NewRaceFreeFake()
			reads := 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					require.Equal(t, client.ObjectKey{Namespace: "tenant", Name: "config"}, key)
					reads++
					if name == failedRead && reads == 1 {
						return errors.New("unavailable")
					}
					end.DeepCopyInto(obj.(*core.ConfigMap))
					return nil
				},
				Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					require.IsType(t, &core.ConfigMapList{}, list)
					require.Equal(t, "tenant", options.Namespace)
					require.Equal(t, "metadata.name=config", options.AsListOptions().FieldSelector)
					require.Equal(t, "before", options.Raw.ResourceVersion)
					return stream, nil
				},
			}).Build()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h, err := watchObject(ctx, c, start, &core.ConfigMapList{})
			require.NoError(t, err)
			defer h.stopWatching()
			switch name {
			case "closed":
				stream.Stop()
			case watchExpired:
				stream.Error(&metav1.Status{Code: 410, Reason: metav1.StatusReasonExpired})
			case "deleted":
				stream.Delete(middle)
			case "wrong kind":
				stream.Modify(&core.Pod{})
			case "canceled":
				cancel()
			default:
				if name == "replaced" {
					middle.UID = "new-config"
				}
				if name == "wrong key" {
					middle.Namespace = "other-tenant"
				}
				stream.Action(watch.Bookmark, end)
				stream.Modify(middle)
				stream.Modify(end)
				stream.Delete(end)
			}
			var seen []string
			observe := func(c *core.ConfigMap) error {
				seen = append(seen, c.ResourceVersion)
				if name == "temporary violation" && c.ResourceVersion == "middle" {
					return errors.New("serving config changed")
				}
				return nil
			}
			require.NoError(t, h.through(ctx, start, observe))
			if name == "through read only" {
				require.NoError(t, h.until(ctx, func() bool { return len(seen) != 0 }, observe))
				require.Equal(t, []string{"middle"}, seen, "stop at the first qualifying event even with a later event queued")
			}
			live := &core.ConfigMap{}
			if name == failedRead {
				require.ErrorContains(t, h.readThrough(ctx, c, live, observe), "unavailable")
				require.Empty(t, seen)
			}
			err = h.readThrough(ctx, c, live, observe)
			if name == "through read only" || name == failedRead {
				require.Equal(t, end, live)
				require.NoError(t, err)
				require.NoError(t, h.through(ctx, end, observe))
				require.Equal(t, []string{"middle", "after"}, seen)
				return
			}
			require.Error(t, err)
			require.ErrorIs(t, h.through(ctx, start, observe), err)
			require.ErrorIs(t, h.readThrough(ctx, c, live, observe), err)
			require.Equal(t, 1, reads)
			if name == watchExpired {
				require.True(t, apierrors.IsResourceExpired(err))
			}
		})
	}
}

// watchNewJob starts from an empty collection, before the request. A
// pre-existing Job, replacement or missed create cannot prove execution.
func watchNewJob(ctx context.Context, c client.WithWatch, key client.ObjectKey) (watch.Interface, error) {
	list := &batch.JobList{}
	space := client.InNamespace(key.Namespace)
	name := client.MatchingFields{"metadata.name": key.Name}
	if err := c.List(ctx, list, space, name); err != nil {
		return nil, err
	}
	if len(list.Items) != 0 || list.ResourceVersion == "" || list.ResourceVersion == "0" {
		return nil, fmt.Errorf("cannot establish absence of Job %s at a collection version", key)
	}
	return c.Watch(ctx, &batch.JobList{}, space, name, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: list.ResourceVersion}})
}

func awaitSnapshotState(ctx context.Context, stream watch.Interface, key client.ObjectKey, owner *api.OpenBaoCluster, want journey.SnapshotState) (*batch.Job, error) {
	var uid types.UID
	for {
		event, err := nextWatchEvent(ctx, stream)
		if err != nil {
			return nil, fmt.Errorf("watch snapshot Job %s: %w", key, err)
		}
		j, ok := event.Object.(*batch.Job)
		if !ok || j.UID == "" || j.DeletionTimestamp != nil || client.ObjectKeyFromObject(j) != key {
			return nil, fmt.Errorf("unexpected Job event for %s", key)
		}
		if uid == "" && event.Type == watch.Added {
			uid = j.UID
		} else if uid != j.UID || event.Type != watch.Modified {
			return nil, fmt.Errorf("lost Job creation or identity for %s", key)
		}
		if err := journey.CheckJobOwner(j, owner); err != nil {
			return nil, err
		}
		got, err := journey.SnapshotJobState(j.Status)
		if err != nil {
			return nil, err
		}
		if got == want {
			return j, nil
		}
		if got == journey.SnapshotFailed || got == journey.SnapshotSucceeded {
			return nil, fmt.Errorf("Job %s reached %s before observing %s", key, got, want)
		}
	}
}

func TestE2EFixtureSnapshotWatch(t *testing.T) {
	owner := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "source-id"}}
	key := client.ObjectKey{Namespace: owner.Namespace, Name: "snapshot"}
	start := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "new",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations:     map[string]string{"openbao.org/owner-uid": string(owner.UID)}}}
	for _, name := range []string{"complete", "existing", "missing version", "missed create", "UID swap", "foreign owner", "premature terminal", "closed", watchExpired} {
		t.Run(name, func(t *testing.T) {
			events := watch.NewRaceFreeFake()
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					opt := (&client.ListOptions{}).ApplyOptions(opts)
					require.Equal(t, key.Namespace, opt.Namespace)
					require.Equal(t, "metadata.name=snapshot", opt.FieldSelector.String())
					if name != "missing version" {
						list.SetResourceVersion("collection")
					}
					if name == "existing" {
						list.(*batch.JobList).Items = []batch.Job{*start}
					}
					return nil
				},
				Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					opt := (&client.ListOptions{}).ApplyOptions(opts)
					require.Equal(t, key.Namespace, opt.Namespace)
					require.Equal(t, "metadata.name=snapshot", opt.FieldSelector.String())
					require.Equal(t, "collection", opt.Raw.ResourceVersion)
					return events, nil
				},
			}).Build()
			stream, err := watchNewJob(t.Context(), c, key)
			if name == "existing" || name == "missing version" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if name == watchExpired {
				events.Error(&metav1.Status{Code: 410, Reason: metav1.StatusReasonExpired})
			}
			events.Action(watch.Bookmark, start)
			if name != "missed create" {
				events.Add(start)
			}
			next := start.DeepCopy()
			condition := batch.JobComplete
			switch name {
			case "UID swap":
				next.UID = "replacement-job"
			case "foreign owner":
				next.OwnerReferences = nil
			case "premature terminal":
				condition = batch.JobFailed
			}
			next.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
			if name != "closed" {
				events.Modify(next)
			}
			events.Stop()
			got, err := awaitSnapshotState(t.Context(), stream, key, owner, journey.SnapshotSucceeded)
			if name == "complete" {
				require.NoError(t, err)
				require.Equal(t, next, got)
			} else {
				require.Error(t, err)
			}
		})
	}
}
