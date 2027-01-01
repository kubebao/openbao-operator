//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
)

// Every read refers to the request accepted by the API, starting with Create.
// Status can advance or clear without changing the generation.
func checkProbeRequest(want, got *api.OpenBaoCluster) error {
	if want.UID == "" || got.UID != want.UID || got.DeletionTimestamp != nil ||
		client.ObjectKeyFromObject(got) != client.ObjectKeyFromObject(want) ||
		got.ResourceVersion == "" || got.ResourceVersion == "0" {
		return fmt.Errorf("lost live cluster %s UID %s", client.ObjectKeyFromObject(want), want.UID)
	}
	if seen, active := want.Status.Upgrade, got.Status.Upgrade; seen != nil && seen.ExecutionID != "" && active != nil && active.ExecutionID != seen.ExecutionID {
		return fmt.Errorf("upgrade execution changed from %s to %s", seen.ExecutionID, active.ExecutionID)
	}
	if got.Generation != want.Generation || got.Spec.Version != want.Spec.Version || got.Spec.Image != want.Spec.Image ||
		!equality.Semantic.DeepEqual(got.Spec.Probes, want.Spec.Probes) ||
		got.Annotations[framework.ReconcileTriggerAnnotationKey] != want.Annotations[framework.ReconcileTriggerAnnotationKey] {
		return fmt.Errorf("expected the requested version, image, probe and reconcile trigger at generation %d", want.Generation)
	}
	return nil
}

// An uncertain PATCH has one readback. A different execution cannot supply the receipt.
func patchProbeRequest(ctx context.Context, c client.Client, before, request *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
	got, err := patchClusterOnce(ctx, c, before, request.DeepCopy())
	if err != nil {
		return nil, err
	}
	want := *request
	want.Generation = before.Generation + 1
	if err := checkProbeRequest(&want, got); err != nil {
		return nil, err
	}
	if before.Status.Upgrade != nil && got.Status.Upgrade == nil {
		return nil, fmt.Errorf("upgrade execution changed during the probe edit")
	}
	return got, nil
}

func watchProbeEditRelease(ctx context.Context, c client.WithWatch, accepted *appsv1.StatefulSet, edited *api.OpenBaoCluster) (<-chan error, error) {
	progress := edited.Status.Upgrade
	if progress == nil || progress.ExecutionID == "" || progress.CompletedAt != nil || progress.Failure != nil {
		return nil, fmt.Errorf("expected an active upgrade in the probe patch response")
	}
	key := client.ObjectKeyFromObject(accepted)
	if key.Namespace == "" || key.Name == "" {
		return nil, fmt.Errorf("missing voter namespace or name")
	}
	held := &appsv1.StatefulSet{}
	if err := c.Get(ctx, key, held); err != nil {
		return nil, fmt.Errorf("read voter StatefulSet after editing the probe: %w", err)
	}
	if client.ObjectKeyFromObject(held) != key || client.ObjectKeyFromObject(edited) != key {
		return nil, fmt.Errorf("expected %s for the held voter StatefulSet and edited cluster", key)
	}
	if err := checkProbePublication(accepted, held); err != nil {
		return nil, err
	}
	if held.Status.UpdatedReplicas >= *held.Spec.Replicas {
		return nil, fmt.Errorf("expected at least one voter awaiting replacement after editing the probe")
	}

	// Each watch starts at its own post-edit resource version. A late GET
	// cannot recover CompletedAt once AdminOps clears the upgrade status.
	voters, err := watchObject(ctx, c, held, &appsv1.StatefulSetList{})
	if err != nil {
		return nil, fmt.Errorf("watch voter replacements after editing the probe: %w", err)
	}
	upgrades, err := watchObject(ctx, c, edited, &api.OpenBaoClusterList{})
	if err != nil {
		voters.stopWatching()
		return nil, fmt.Errorf("watch upgrade after editing the probe: %w", err)
	}
	executionID := progress.ExecutionID
	result := make(chan error, 1)
	go func() {
		defer voters.stopWatching()
		defer upgrades.stopWatching()
		result <- observeProbeEditRelease(ctx, voters, upgrades, held, executionID)
	}()
	return result, nil
}

func observeProbeEditRelease(
	ctx context.Context,
	voterWatch *objectHistory[*appsv1.StatefulSet],
	upgradeWatch *objectHistory[*api.OpenBaoCluster],
	held *appsv1.StatefulSet,
	executionID string,
) error {
	// Either stream can reach its checkpoint first. Keep reading the other
	// stream even if AdminOps has already cleared the completed upgrade.
	voters, upgrades := voterWatch.stream.ResultChan(), upgradeWatch.stream.ResultChan()
	for voters != nil || upgrades != nil {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for voter release and upgrade completion after the probe edit: %w", ctx.Err())
		case event, open := <-voters:
			if !open {
				return fmt.Errorf("watch closed before all voters reached revision %s", held.Status.UpdateRevision)
			}
			if event.Type == watch.Error {
				return fmt.Errorf("watch voter replacements: %w", apierrors.FromObject(event.Object))
			}
			sts, ok := event.Object.(*appsv1.StatefulSet)
			if !ok || event.Type != watch.Modified {
				return fmt.Errorf("unexpected voter watch event %s for %T", event.Type, event.Object)
			}
			if !voterWatch.live(sts) {
				return fmt.Errorf("voter identity changed before release of %s", voterWatch.key)
			}
			if err := checkProbePublication(held, sts); err != nil {
				return err
			}
			if sts.Status.UpdatedReplicas == *held.Spec.Replicas && sts.Status.ReadyReplicas == *held.Spec.Replicas {
				voters = nil
			}
		case event, open := <-upgrades:
			if !open {
				return fmt.Errorf("watch closed before upgrade completion")
			}
			if event.Type == watch.Error {
				return fmt.Errorf("watch upgrade: %w", apierrors.FromObject(event.Object))
			}
			cluster, ok := event.Object.(*api.OpenBaoCluster)
			if !ok || event.Type != watch.Modified {
				return fmt.Errorf("unexpected upgrade watch event %s for %T", event.Type, event.Object)
			}
			if !upgradeWatch.live(cluster) {
				return fmt.Errorf("lost cluster identity for %s before upgrade completion", upgradeWatch.key)
			}
			progress := cluster.Status.Upgrade
			if progress == nil || progress.ExecutionID != executionID || progress.Failure != nil {
				return fmt.Errorf("original upgrade ended without a successful checkpoint")
			}
			if probes := cluster.Spec.Probes; probes == nil || probes.Startup == nil || probes.Startup.FailureThreshold != 181 {
				return fmt.Errorf("expected the requested startup probe threshold to remain 181")
			}
			if progress.CompletedAt != nil {
				if cluster.Status.CurrentVersion != progress.TargetVersion || progress.TargetVersion == "" {
					return fmt.Errorf("upgrade completed without recording the accepted version")
				}
				upgrades = nil
			}
		}
	}
	return nil
}

func checkProbePublication(accepted, current *appsv1.StatefulSet) error {
	if current.UID != accepted.UID || current.Status.UpdateRevision == "" || current.Status.UpdateRevision != accepted.Status.UpdateRevision ||
		current.Status.ObservedGeneration < current.Generation || current.Spec.Replicas == nil || !ptr.Equal(current.Spec.Replicas, accepted.Spec.Replicas) ||
		current.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType ||
		!equality.Semantic.DeepEqual(current.Spec.Template, accepted.Spec.Template) {
		return fmt.Errorf("voter identity, revision or template changed before release")
	}
	return nil
}

func probeEditFixture() (*appsv1.StatefulSet, *appsv1.StatefulSet, *api.OpenBaoCluster) {
	accepted := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "voters", UID: "voter-uid", ResourceVersion: "10",
	}}
	accepted.Status.UpdateRevision = "accepted"
	accepted.Spec.Replicas = ptr.To(int32(3))
	accepted.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	accepted.Status.CurrentRevision = "previous-voter-revision"
	// A release between the pre-edit read and the post-edit read cannot count.
	held := accepted.DeepCopy()
	held.ResourceVersion = "20"
	held.Status.UpdatedReplicas = 1
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "voters", UID: "cluster-uid", ResourceVersion: "15",
	}}
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 181}}
	cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "execution-id", TargetVersion: "v2"}
	return accepted, held, cluster
}

func TestE2EFixtureProbeEditReadback(t *testing.T) {
	const trigger = framework.ReconcileTriggerAnnotationKey
	_, _, before := probeEditFixture()
	before.Generation = 2
	before.Spec.Version, before.Spec.Image = "v1", "bao:v1"
	before.Spec.Probes.Startup.FailureThreshold = 180
	request := before.DeepCopy()
	request.Spec.Version, request.Spec.Image = "v2", "bao:v2"
	request.Spec.Probes.Startup.FailureThreshold = 181
	request.Annotations = map[string]string{trigger: "stamp"}
	applied := request.DeepCopy()
	applied.Generation, applied.ResourceVersion = 3, "new-cursor"

	for name, change := range map[string]func(*api.OpenBaoCluster){
		"committed":        nil,
		"unchanged":        func(c *api.OpenBaoCluster) { before.DeepCopyInto(c) },
		"stamp only":       func(c *api.OpenBaoCluster) { c.Spec = before.Spec },
		"spec only":        func(c *api.OpenBaoCluster) { c.Annotations = nil },
		"other trigger":    func(c *api.OpenBaoCluster) { c.Annotations[trigger] = "later" },
		"wrong generation": func(c *api.OpenBaoCluster) { c.Generation++ },
		"old image":        func(c *api.OpenBaoCluster) { c.Spec.Image = "bao:v1" },
		"old version":      func(c *api.OpenBaoCluster) { c.Spec.Version = "v1" },
		"old probe":        func(c *api.OpenBaoCluster) { c.Spec.Probes.Startup.FailureThreshold = 180 },
		"retry":            func(c *api.OpenBaoCluster) { c.Status.Upgrade.ExecutionID = "retry" },
		"cleared":          func(c *api.OpenBaoCluster) { c.Status.Upgrade = nil },
		"replaced":         func(c *api.OpenBaoCluster) { c.UID = "replacement-on-readback" },
		"deleting":         func(c *api.OpenBaoCluster) { c.DeletionTimestamp = ptr.To(metav1.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			reads, writes := 0, 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					writes++
					return context.DeadlineExceeded
				},
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					reads++
					read := obj.(*api.OpenBaoCluster)
					applied.DeepCopyInto(read)
					if change != nil {
						change(read)
					}
					return nil
				},
			}).Build()
			got, err := patchProbeRequest(t.Context(), c, before, request)
			require.Equal(t, 1, writes)
			require.Equal(t, 1, reads)
			if change == nil {
				require.NoError(t, err)
				require.Equal(t, applied, got)
			} else {
				require.Error(t, err)
				require.False(t, apierrors.IsConflict(err))
				require.Nil(t, got)
			}
		})
	}

	// A lost initial reply can already include the first execution.
	retry := applied.DeepCopy()
	retry.Status.Upgrade.ExecutionID = "another-execution"
	require.Error(t, checkProbeRequest(applied, retry))

	// Clearing status is expected after completion. The cluster must still be the original one.
	final := applied.DeepCopy()
	final.Status.Upgrade = nil
	require.NoError(t, checkProbeRequest(applied, final))
	final.UID = "replacement-after-completion"
	require.Error(t, checkProbeRequest(applied, final))
}

func TestE2EFixtureProbeEditRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *api.OpenBaoCluster)
		want   string
	}{
		{name: "release and completion observed after cleanup"},
		{name: "only pre-edit progress", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Status.UpdatedReplicas = 1
		}, want: "watch closed"},
		{name: "one voter still starting", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Status.ReadyReplicas = 2
		}, want: "watch closed"},
		{name: "strategy changed", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
		}, want: "changed before release"},
		{name: "replaced StatefulSet", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.UID = "different-pool"
		}, want: "changed before release"},
		{name: "deleting StatefulSet", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.DeletionTimestamp = ptr.To(metav1.Now())
		}, want: "voter identity changed before release"},
		{name: "wrong voter key", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Namespace = "foreign-voter-namespace"
		}, want: "voter identity changed before release"},
		{name: "unversioned voter event", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.ResourceVersion = ""
		}, want: "voter identity changed before release"},
		{name: "different revision", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Status.UpdateRevision = "published-early"
		}, want: "changed before release"},
		{name: "different template", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Spec.Template.Labels = map[string]string{"changed": "true"}
		}, want: "changed before release"},
		{name: "replacement cluster with same execution ID", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.UID = "replacement-during-upgrade"
		}, want: "lost cluster identity"},
		{name: "deleting cluster with same execution ID", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.DeletionTimestamp = ptr.To(metav1.Now())
		}, want: "lost cluster identity"},
		{name: "wrong cluster key", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Name = "foreign-cluster"
		}, want: "lost cluster identity"},
		{name: "unversioned cluster event", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.ResourceVersion = ""
		}, want: "lost cluster identity"},
		{name: "new attempt", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.ExecutionID = "retry"
		}, want: "without a successful checkpoint"},
		{name: "failure", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "Failed"}
		}, want: "without a successful checkpoint"},
		{name: "cleared without completion", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade = nil
		}, want: "without a successful checkpoint"},
		{name: "completed without installing target", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.CurrentVersion = "v1"
		}, want: "without recording the accepted version"},
		{name: "withdrawn edit", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Spec.Probes.Startup.FailureThreshold = 180
		}, want: "remain 181"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			accepted, held, cluster := probeEditFixture()
			next := held.DeepCopy()
			next.ResourceVersion = "22"
			next.Status.UpdatedReplicas, next.Status.ReadyReplicas = 3, 3
			completed := cluster.DeepCopy()
			completed.ResourceVersion = "17"
			completed.Status.CurrentVersion = completed.Status.Upgrade.TargetVersion
			completed.Status.Upgrade.CompletedAt = ptr.To(metav1.Now())
			cleared := completed.DeepCopy()
			cleared.ResourceVersion = "18"
			cleared.Status.Upgrade = nil
			if tt.change != nil {
				tt.change(next, completed)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(held, cleared).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					require.Equal(t, "tenant", options.Namespace)
					require.Equal(t, "metadata.name=voters", options.AsListOptions().FieldSelector)
					events := watch.NewRaceFreeFake()
					switch list.(type) {
					case *appsv1.StatefulSetList:
						require.Equal(t, "20", options.Raw.ResourceVersion)
						pending := held.DeepCopy()
						pending.ResourceVersion = "21"
						events.Modify(pending)
						events.Modify(next)
					case *api.OpenBaoClusterList:
						require.Equal(t, "15", options.Raw.ResourceVersion)
						active := cluster.DeepCopy()
						active.ResourceVersion = "16"
						events.Modify(active)
						events.Modify(completed)
						events.Modify(cleared)
					default:
						t.Fatalf("unexpected watch for %T", list)
					}
					events.Stop()
					return events, nil
				},
			}).Build()
			release, err := watchProbeEditRelease(t.Context(), c, accepted, cluster)
			require.NoError(t, err)
			if tt.want != "" {
				require.ErrorContains(t, <-release, tt.want)
				return
			}
			require.NoError(t, <-release)
		})
	}
}

func TestE2EFixtureProbeEditWatchStart(t *testing.T) {
	for _, field := range []string{"namespace", "name"} {
		t.Run("missing "+field, func(t *testing.T) {
			accepted, _, cluster := probeEditFixture()
			if field == "namespace" {
				accepted.Namespace = ""
			} else {
				accepted.Name = ""
			}
			release, err := watchProbeEditRelease(t.Context(), fake.NewClientBuilder().Build(), accepted, cluster)
			require.ErrorContains(t, err, "missing voter namespace or name")
			require.Nil(t, release)
		})
	}

	for _, stream := range []string{"voter", "upgrade"} {
		for _, tt := range []struct {
			name   string
			change func(*metav1.ObjectMeta)
			want   string
		}{
			{"empty resource version", func(m *metav1.ObjectMeta) { m.ResourceVersion = "" }, "live UID and resource version"},
			{"zero resource version", func(m *metav1.ObjectMeta) { m.ResourceVersion = "0" }, "live UID and resource version"},
			{"missing UID", func(m *metav1.ObjectMeta) { m.UID = "" }, "live UID and resource version"},
			{"deleting", func(m *metav1.ObjectMeta) { m.DeletionTimestamp = ptr.To(metav1.Now()) }, "live UID and resource version"},
			{"wrong namespace", func(m *metav1.ObjectMeta) { m.Namespace = "other-tenant" }, "expected tenant/voters"},
			{"wrong name", func(m *metav1.ObjectMeta) { m.Name = "foreign-cluster" }, "expected tenant/voters"},
			{"rejected cursor", func(m *metav1.ObjectMeta) { m.ResourceVersion = "rejected" }, "invalid resource version"},
		} {
			t.Run(stream+"/"+tt.name, func(t *testing.T) {
				accepted, held, cluster := probeEditFixture()
				if stream == "voter" {
					tt.change(&held.ObjectMeta)
					// A missing UID on both reads must fail even when the UIDs match.
					accepted.UID = held.UID
				} else {
					tt.change(&cluster.ObjectMeta)
				}
				var voters *watch.RaceFreeFakeWatcher
				c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
					Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
						require.Equal(t, client.ObjectKey{Namespace: "tenant", Name: "voters"}, key)
						held.DeepCopyInto(obj.(*appsv1.StatefulSet))
						return nil
					},
					Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
						if (&client.ListOptions{}).ApplyOptions(opts).Raw.ResourceVersion == "rejected" {
							return nil, apierrors.NewBadRequest("invalid resource version")
						}
						require.Equal(t, "upgrade", stream, "opened a watch with an invalid voter cursor")
						require.IsType(t, &appsv1.StatefulSetList{}, list, "opened a watch with an invalid cluster cursor")
						voters = watch.NewRaceFreeFake()
						return voters, nil
					},
				}).Build()
				release, err := watchProbeEditRelease(t.Context(), c, accepted, cluster)
				require.ErrorContains(t, err, tt.want)
				require.Nil(t, release)
				if tt.name == "rejected cursor" {
					require.True(t, apierrors.IsBadRequest(err))
				}
				if voters != nil {
					require.True(t, voters.IsStopped(), "stop the voter watch if the upgrade watch cannot start")
				}
			})
		}
	}
}

func TestE2EFixtureProbeEditWatchGap(t *testing.T) {
	const (
		closed   = "closed"
		canceled = "canceled"
	)
	for _, stream := range []string{"voter", "upgrade"} {
		for _, gap := range []string{closed, watchExpired, "relist", "deleted", "replaced before checkpoint", canceled} {
			t.Run(stream+"/"+gap, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					accepted, held, cluster := probeEditFixture()
					voters, upgrades := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
					c := fake.NewClientBuilder().WithObjects(held).WithInterceptorFuncs(interceptor.Funcs{
						Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
							if _, ok := list.(*appsv1.StatefulSetList); ok {
								return voters, nil
							}
							require.IsType(t, &api.OpenBaoClusterList{}, list)
							return upgrades, nil
						},
					}).Build()
					release, err := watchProbeEditRelease(ctx, c, accepted, cluster)
					require.NoError(t, err)
					events, obj := voters, runtime.Object(held)
					if stream == "upgrade" {
						events, obj = upgrades, cluster
					}
					switch gap {
					case closed:
						events.Stop()
					case watchExpired:
						events.Error(&metav1.Status{Code: 410, Reason: metav1.StatusReasonExpired})
					case "relist":
						events.Add(obj)
					case "deleted":
						events.Delete(obj)
					case "replaced before checkpoint":
						replacement := obj.DeepCopyObject().(client.Object)
						replacement.SetUID("transient-replacement")
						events.Modify(replacement)
						events.Modify(obj)
					case canceled:
						cancel()
					}
					synctest.Wait()
					require.Len(t, release, 1, "the other watch is idle")
					err = <-release
					switch gap {
					case closed:
						require.ErrorContains(t, err, "watch closed")
					case watchExpired:
						require.True(t, apierrors.IsResourceExpired(err))
					case "replaced before checkpoint":
						require.ErrorContains(t, err, "identity")
					case canceled:
						require.ErrorIs(t, err, context.Canceled)
					default:
						require.ErrorContains(t, err, "unexpected "+stream+" watch event")
					}
					require.True(t, voters.IsStopped())
					require.True(t, upgrades.IsStopped())
				})
			})
		}
	}
}
