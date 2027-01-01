//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// checkedRemoval runs the final check like the Raft adapter: only while the
// peer exists, immediately before its removal.
type checkedRemoval struct {
	peers         int32
	removals      int
	before, after func()
}

func (r *checkedRemoval) RemoveVoterForScaleDown(
	ctx context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, _ int32, check func(context.Context) error,
) (bool, error) {
	if r.peers < from {
		return false, nil
	}
	if r.before != nil {
		r.before()
	}
	if err := check(ctx); err != nil {
		return false, err
	}
	r.removals++
	r.peers--
	if r.after != nil {
		r.after()
	}
	return true, nil
}

func (r *checkedRemoval) RemoveReadReplicaForScaleDown(
	ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, name string, from, to int32, check func(context.Context) error,
) error {
	_, err := r.RemoveVoterForScaleDown(ctx, logger, c, name, from, to, check)
	return err
}

func (f *restoreScaleDownFixture) checkRemovals(t *testing.T) *checkedRemoval {
	t.Helper()
	f.requestScaleDown(t)
	raft := &checkedRemoval{peers: *f.target.Spec.Replicas}
	f.deps.ScaleDown.Runtime, f.deps.ScaleDown.ReadReplicaRuntime = raft, raft
	return raft
}

func (f *restoreScaleDownFixture) pass(t *testing.T) error {
	t.Helper()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
	_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster)
	return err
}

func (f *restoreScaleDownFixture) liveTarget(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	live := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), live))
	return live
}

// finish expects one removal within the passes that a restored input can need.
func (f *restoreScaleDownFixture) finish(t *testing.T, raft *checkedRemoval) {
	t.Helper()
	for range 2 {
		if raft.removals == 0 {
			require.NoError(t, f.pass(t))
		}
	}
	require.Equal(t, 1, raft.removals)
	f.checkCount(t, *f.target.Spec.Replicas-1)
}

type voterStartupInput struct {
	name    string
	key     func(*api.OpenBaoCluster) string
	object  func() client.Object
	recover bool // the operator can recreate it
}

func voterStartupInputs() []voterStartupInput {
	secret := func() client.Object { return &corev1.Secret{} }
	configMap := func() client.Object { return &corev1.ConfigMap{} }
	return []voterStartupInput{
		{name: "configuration", key: resourceidentity.ConfigMapName, object: configMap, recover: true},
		{name: "completed self-init marker", key: resourceidentity.ConfigInitMapName, object: configMap, recover: true},
		{name: "unseal key", key: resourceidentity.UnsealSecretName, object: secret},
		{name: "TLS Secret", key: resourceidentity.TLSServerSecretName, object: secret},
	}
}

// remove deletes the input and returns a function that recreates it.
func (in voterStartupInput) remove(t *testing.T, f *restoreScaleDownFixture) func() {
	t.Helper()
	obj := in.object()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: in.key(f.cluster)}, obj))
	writer := client.Client(f.operator)
	if in.name == "TLS Secret" { // the fixture creates it as an external Secret
		writer = k8sClient
	}
	require.NoError(t, writer.Delete(ctx, obj))
	return func() {
		obj.SetUID("")
		obj.SetResourceVersion("")
		require.NoError(t, writer.Create(ctx, obj))
	}
}

func TestVoterRemovalWaitsForStartupInputs(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, in := range voterStartupInputs() {
		t.Run("missing "+in.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, false)
			raft := f.checkRemovals(t)
			var restore func()
			raft.before = func() { restore = in.remove(t, f) }
			err := f.pass(t)
			require.Zero(t, raft.removals)
			f.checkCount(t, 3)
			raft.before = nil
			if in.recover {
				require.NoError(t, err)
			} else {
				for range 2 {
					reason, _ := operatorerrors.Reason(err)
					require.Equal(t, constants.ReasonVoterStartupInputsMissing, reason, "%v", err)
					require.ErrorContains(t, err, in.key(f.cluster))
					err = f.pass(t)
					require.Zero(t, raft.removals)
				}
				restore()
			}
			f.finish(t, raft)
		})
		t.Run("unreadable "+in.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, false)
			raft := f.checkRemovals(t)
			unreadable, reads := false, 0
			raft.before = func() { unreadable = true }
			f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj.(type) {
					case *corev1.ConfigMap, *corev1.Secret, *metav1.PartialObjectMetadata:
						if unreadable && key.Name == in.key(f.cluster) {
							reads++
							return errors.New("injected startup input read failure")
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			require.NoError(t, f.pass(t))
			require.Positive(t, reads)
			require.Zero(t, raft.removals)
			f.checkCount(t, 3)
			unreadable, raft.before = false, nil
			f.finish(t, raft)
		})
	}
}

// Raft has already removed the peer, so a later loss must not keep its Pod.
func TestConfirmedPeerRemovalIgnoresLaterInputLoss(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, in := range voterStartupInputs() {
		for _, pool := range []string{"voter", "reader"} {
			for _, write := range []string{"completed", "interrupted"} {
				t.Run(in.name+"/"+pool+"/"+write+" count write", func(t *testing.T) {
					f := newRestoreScaleDown(t, 3, pool == "reader")
					raft := f.checkRemovals(t)
					stopped := false
					raft.after = func() { in.remove(t, f); stopped = write == "interrupted" }
					f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if stopped {
								return errors.New("injected stop after peer removal")
							}
							return c.Get(ctx, key, obj, opts...)
						},
					})
					err := f.pass(t)
					if stopped {
						require.Error(t, err)
						f.checkCount(t, *f.target.Spec.Replicas)
						stopped = false
						err = f.pass(t)
					}
					require.NoError(t, err)
					require.Equal(t, 1, raft.removals)
					f.checkCount(t, *f.target.Spec.Replicas-1)
				})
			}
		}
	}
}

func TestPeerRemovalRechecksPool(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	setStatus := func(change func(*appsv1.StatefulSetStatus)) func(*testing.T, *restoreScaleDownFixture) func() {
		return func(t *testing.T, f *restoreScaleDownFixture) func() {
			live := f.liveTarget(t)
			settled := live.Status
			change(&live.Status)
			require.NoError(t, k8sClient.Status().Update(ctx, live))
			return func() {
				live := f.liveTarget(t)
				settled.ObservedGeneration = live.Generation
				live.Status = settled
				require.NoError(t, k8sClient.Status().Update(ctx, live))
			}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *restoreScaleDownFixture) func()
	}{
		{"unready Pod", setStatus(func(s *appsv1.StatefulSetStatus) { s.ReadyReplicas-- })},
		{"new revision", setStatus(func(s *appsv1.StatefulSetStatus) { s.UpdateRevision, s.UpdatedReplicas = "later", 0 })},
		{"owner record removed", func(t *testing.T, f *restoreScaleDownFixture) func() {
			live := f.liveTarget(t)
			before := live.DeepCopy()
			delete(live.Annotations, constants.AnnotationOpenBaoOwnerUID)
			require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(before)))
			return func() {}
		}},
	} {
		for _, pool := range []string{"voter", "reader"} {
			t.Run(pool+"/"+tc.name, func(t *testing.T) {
				f := newRestoreScaleDown(t, 3, pool == "reader")
				raft := f.checkRemovals(t)
				var restore func()
				raft.before = func() { restore = tc.change(t, f) }
				require.NoError(t, f.pass(t))
				require.Zero(t, raft.removals)
				f.checkCount(t, *f.target.Spec.Replicas)
				raft.before = nil
				restore()
				f.finish(t, raft)
			})
		}
	}
}

// Replica patches do not add the owner UID that later checks require.
func TestLegacyPoolOwnerRecordedBeforePeerRemoval(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name         string
		reader       bool
		voterRequest bool
	}{
		{name: "voter"},
		{name: "reader", reader: true},
		{name: "reader during voter reduction", reader: true, voterRequest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, tc.reader)
			c := f.cluster
			setMaintenance := func(enabled bool) {
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				c.Spec.Maintenance = &api.MaintenanceConfig{Enabled: enabled}
				require.NoError(t, k8sClient.Update(ctx, c))
			}
			setMaintenance(true)
			require.NoError(t, f.pass(t))
			live := f.liveTarget(t)
			require.Equal(t, "true", live.Annotations[constants.AnnotationMaintenance])
			before := live.DeepCopy()
			delete(live.Annotations, constants.AnnotationOpenBaoOwnerUID)
			require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(before)))
			live.Status.ObservedGeneration = live.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, live))
			setMaintenance(false)
			if tc.voterRequest {
				c.Spec.Replicas = 1
				require.NoError(t, k8sClient.Update(ctx, c))
				raft := &checkedRemoval{peers: 3}
				f.deps.ScaleDown.Runtime = raft
				f.requireOwnerBeforeRemoval(t, raft, before)
				return
			}
			f.requireOwnerBeforeRemoval(t, f.checkRemovals(t), before)
			f.checkCount(t, *f.target.Spec.Replicas-1)
		})
	}
}

func (f *restoreScaleDownFixture) requireOwnerBeforeRemoval(t *testing.T, raft *checkedRemoval, before *appsv1.StatefulSet) {
	t.Helper()
	require.NoError(t, f.pass(t))
	require.Zero(t, raft.removals)
	stamped := f.liveTarget(t)
	require.Equal(t, string(f.cluster.UID), stamped.Annotations[constants.AnnotationOpenBaoOwnerUID])
	require.Equal(t, before.Spec, stamped.Spec)
	raft.before = func() {
		require.NotContains(t, f.liveTarget(t).Annotations, constants.AnnotationMaintenance)
	}
	require.NoError(t, f.pass(t))
	require.Equal(t, 1, raft.removals)
}

func TestPeerRemovalRejectsForeignOwner(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, pool := range []string{"voter", "reader"} {
		t.Run(pool, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, pool == "reader")
			live := f.liveTarget(t)
			before := live.DeepCopy()
			live.Annotations[constants.AnnotationOpenBaoOwnerUID] = "earlier-cluster"
			require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(before)))
			raft := f.checkRemovals(t)
			for range 2 {
				_ = f.pass(t) // The error depends on which check finds it first.
				require.Zero(t, raft.removals)
				f.checkCount(t, *f.target.Spec.Replicas)
				require.Equal(t, "earlier-cluster", f.liveTarget(t).Annotations[constants.AnnotationOpenBaoOwnerUID])
			}
		})
	}
}
