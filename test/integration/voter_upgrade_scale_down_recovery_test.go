//go:build integration

package integration

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func publishFrozenVoterUpgrade(t *testing.T, f *voterScaleDownFixture) *appsv1.StatefulSet {
	t.Helper()
	cluster := f.cluster
	cluster.Spec.Version = scaleDownTargetVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, cluster))
	frozen := f.reconcile(t)
	require.Equal(t, cluster.Spec.Replicas, *frozen.Spec.UpdateStrategy.RollingUpdate.Partition)
	reportVoterRollout(t, f.original, frozen, cluster.Spec.Replicas, scaleDownInitialVersion)
	return frozen
}

func TestScaleDownAfterFrozenUpgradePublication(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("configurationChange=%t", changed), func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 5)
			cluster := f.cluster
			frozen := publishFrozenVoterUpgrade(t, f)

			cluster.Spec.Replicas = 3
			if changed {
				cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			// Revalidate the rendered target before preparing a membership change.
			refreshed := f.reconcile(t)
			require.Empty(t, f.raft.steps)
			require.Equal(t, frozen.Spec, refreshed.Spec)
			if changed {
				require.Equal(t, frozen.Annotations, refreshed.Annotations)
				// Deferring a different template can still run the ordinary
				// rollout step. Fresh Raft samples cannot release this upgrade.
				manager := workload.NewManager(f.operator, k8sScheme, "").WithRaftMembershipReader(f.raft)
				for range 2 {
					_, err := manager.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
					require.NoError(t, err)
					f.raft.index++
				}
				next := f.reconcile(t)
				require.Empty(t, f.raft.steps)
				require.Equal(t, frozen.Spec, next.Spec)

				cluster.Spec.Configuration = nil
				require.NoError(t, k8sClient.Update(ctx, cluster))
				refreshed = f.reconcile(t)
				require.Empty(t, f.raft.steps)
				require.Equal(t, frozen.Spec, refreshed.Spec)
			}
			source := refreshed.Annotations[constants.AnnotationClusterGeneration]
			require.Equal(t, strconv.FormatInt(cluster.Generation, 10), source)
			for _, size := range []int32{4, 3} {
				applied := f.reconcile(t)
				require.Equal(t, size, *applied.Spec.Replicas)
				require.GreaterOrEqual(t, *applied.Spec.UpdateStrategy.RollingUpdate.Partition, size)
				require.Equal(t, frozen.Spec.Template, applied.Spec.Template)
				applied.Status.ObservedGeneration = applied.Generation
				applied.Status.CurrentReplicas, applied.Status.ReadyReplicas, applied.Status.Replicas = size, size, size
				require.NoError(t, k8sClient.Status().Update(ctx, applied))
				f.raft.voters = int(size)
			}
			require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, f.raft.steps)
		})
	}
}

type readScaleDownRecorder struct {
	steps [][2]int32
}

func (r *readScaleDownRecorder) PrepareReadReplicaScaleDown(
	_ context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32,
) error {
	r.steps = append(r.steps, [2]int32{from, to})
	return nil
}

func TestFrozenVoterRefreshBeforeReadScaleDown(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	frozen := publishFrozenVoterUpgrade(t, f)
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	reader.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: reader.Generation, Replicas: 2, ReadyReplicas: 2, CurrentReplicas: 2,
		UpdatedReplicas: 2, CurrentRevision: "read", UpdateRevision: "read",
	}
	require.NoError(t, k8sClient.Status().Update(ctx, reader))
	original := reader.DeepCopy()

	cluster.Spec.Replicas = 3
	cluster.Spec.ReadReplicas.Replicas = 1
	// Neither the conflicting edit nor the successful refresh authorizes a removal.
	for _, config := range []*api.OpenBaoConfiguration{{LogLevel: "debug"}, nil} {
		cluster.Spec.Configuration = config
		require.NoError(t, k8sClient.Update(ctx, cluster))
		got := f.reconcile(t)
		require.Empty(t, reads.steps)
		require.Empty(t, f.raft.steps)
		require.Equal(t, frozen.Spec, got.Spec)
		require.NoError(t, k8sClient.Get(ctx, key, reader))
		require.Equal(t, original.Spec, reader.Spec)
	}
	f.reconcile(t)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.EqualValues(t, 1, *reader.Spec.Replicas)
}

func TestFrozenVoterRefreshMaintenance(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	frozen := publishFrozenVoterUpgrade(t, f)
	f.cluster.Spec.Replicas = 3
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	checkMaintenanceDuringVoterHold(t, f.cluster, frozen, func() *appsv1.StatefulSet { return f.reconcile(t) })
	require.Empty(t, f.raft.steps)
}

func TestFrozenVoterUpgradeWithdrawal(t *testing.T) {
	for _, tt := range []struct {
		name     string
		replicas int32
		replaced bool
	}{
		{name: "live count", replicas: 5},
		{name: "scale-down pending", replicas: 3},
		{name: "replacement observed", replicas: 5, replaced: true},
		{name: "replacement observed with scale-down", replicas: 3, replaced: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testFrozenVoterUpgradeWithdrawal(t, tt.replicas, tt.replaced)
		})
	}
}

func testFrozenVoterUpgradeWithdrawal(t *testing.T, replicas int32, replaced bool) {
	t.Helper()
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	frozen := publishFrozenVoterUpgrade(t, f)
	cluster.Spec.Replicas = replicas
	cluster.Spec.Version = scaleDownInitialVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, cluster))

	frozen.Status.ObservedGeneration--
	require.NoError(t, k8sClient.Status().Update(ctx, frozen))
	stale := f.reconcile(t)
	require.Equal(t, frozen.Spec, stale.Spec)
	stale.Status.ObservedGeneration = stale.Generation
	if replaced {
		stale.Status.CurrentReplicas--
		stale.Status.UpdatedReplicas++
	}
	require.NoError(t, k8sClient.Status().Update(ctx, stale))
	got := f.reconcile(t)
	require.Empty(t, f.raft.steps)
	require.Nil(t, cluster.Status.Upgrade)
	if replaced {
		require.Equal(t, frozen.Spec, got.Spec)
		require.Equal(t, scaleDownTargetVersion, got.Annotations[constants.AnnotationVoterTemplateVersion])
		return
	}
	require.Equal(t, cluster.Spec.Version, got.Annotations[constants.AnnotationVoterTemplateVersion])
	require.Equal(t, f.original.Spec.Template, got.Spec.Template)
	require.Equal(t, frozen.Spec.UpdateStrategy, got.Spec.UpdateStrategy)
	require.EqualValues(t, 5, *got.Spec.Replicas)
	if replicas < *got.Spec.Replicas {
		// The controller must observe the restored template before a decrement.
		got = f.reconcile(t)
		require.Empty(t, f.raft.steps)
		got.Status.ObservedGeneration = got.Generation
		got.Status.UpdateRevision = got.Status.CurrentRevision
		got.Status.UpdatedReplicas = *got.Spec.Replicas
		require.NoError(t, k8sClient.Status().Update(ctx, got))
		next := f.reconcile(t)
		require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
		require.EqualValues(t, 4, *next.Spec.Replicas)
		require.Equal(t, f.original.Spec.Template, next.Spec.Template)
	}
}

func TestInterruptedFrozenVoterScaleDown(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminating=%t", terminating), func(t *testing.T) {
			testInterruptedFrozenVoterScaleDown(t, terminating)
		})
	}
}

func testInterruptedFrozenVoterScaleDown(t *testing.T, terminating bool) {
	t.Helper()
	f := newVoterScaleDownFixture(t, 5)
	cluster, operator, raft := f.cluster, f.operator, f.raft
	deps := f.deps
	key := client.ObjectKeyFromObject(cluster)
	reconcile := func() *appsv1.StatefulSet { return f.reconcile(t) }
	cluster.Spec.Replicas = 3
	cluster.Spec.Version = scaleDownTargetVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, cluster))
	frozen := reconcile()
	require.EqualValues(t, 4, *frozen.Spec.Replicas)
	require.Equal(t, [][2]int32{{5, 4}}, raft.steps)
	require.GreaterOrEqual(t, *frozen.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	raft.voters = 4
	reportVoterRollout(t, f.original, frozen, 4, scaleDownInitialVersion)

	// Fail only the apply after Raft removed voter 3. Preserve any partition
	// change made by the operator before that request.
	const failure = "injected post-removal failure"
	blocked := deps
	blocked.Kubernetes.Client = interceptor.NewClient(operator, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption,
		) error {
			if object, ok := obj.(client.Object); ok && object.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
				require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
				raft.voters = 3
				return apierrors.NewServiceUnavailable(failure)
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	_, err := app.NewInfraReconciler(blocked).Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorContains(t, err, failure)
	interrupted := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, interrupted))
	require.EqualValues(t, 4, *interrupted.Spec.Replicas)
	require.GreaterOrEqual(t, *interrupted.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	markDepartingVoterUnavailable(t, operator, interrupted, terminating)

	resumed := reconcile()
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	expected := interrupted.Spec.DeepCopy()
	*expected.Replicas = 3
	require.Equal(t, *expected, resumed.Spec)
	require.Equal(t, interrupted.Annotations, resumed.Annotations)
	require.Nil(t, cluster.Status.Upgrade)
}

func markDepartingVoterUnavailable(t *testing.T, operator client.Client, sts *appsv1.StatefulSet, terminating bool) {
	t.Helper()
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, *sts.Spec.Replicas-1)}
	victim := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, key, victim))
	victim.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, victim))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.ReadyReplicas--
	if terminating {
		before := victim.DeepCopy()
		victim.Finalizers = append(victim.Finalizers, "test.openbao.org/hold")
		require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(before)))
		t.Cleanup(func() {
			base := victim.DeepCopy()
			victim.Finalizers = before.Finalizers
			require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(base)))
		})
		require.NoError(t, operator.Delete(ctx, victim, client.Preconditions{UID: &victim.UID}))
		require.NoError(t, k8sClient.Get(ctx, key, victim))
		require.NotNil(t, victim.DeletionTimestamp)
		sts.Status.CurrentReplicas--
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}
