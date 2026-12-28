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
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func (f *voterScaleDownFixture) updateVersion(t *testing.T, version string) {
	t.Helper()
	f.cluster.Spec.Version = version
	f.cluster.Spec.Image = "openbao/openbao:" + version
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
}

func publishFrozenVoterUpgrade(t *testing.T, f *voterScaleDownFixture) *appsv1.StatefulSet {
	t.Helper()
	cluster := f.cluster
	f.updateVersion(t, scaleDownTargetVersion)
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
	_ context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32, _ func(context.Context) error,
) error {
	r.steps = append(r.steps, [2]int32{from, to})
	return nil
}

func (f *voterScaleDownFixture) reportReadyReadPool(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	cluster := f.cluster
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.Equal(t, cluster.Spec.Image, reader.Annotations[constants.AnnotationResolvedMainImage])
	f.reportSettledPool(t, reader)
	return reader
}

func (f *voterScaleDownFixture) reportSettledPool(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	reportVoterRollout(t, sts, sts, 0, f.cluster.Spec.Version)
	sts.Status.CurrentRevision, sts.Status.CurrentReplicas = sts.Status.UpdateRevision, *sts.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

func TestInterruptedReadScaleDownBeforeVoterRemoval(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	require.NoError(t, k8sClient.Update(ctx, cluster))
	f.reportSettledPool(t, f.reconcile(t))
	reader := f.reportReadyReadPool(t)
	key := client.ObjectKeyFromObject(reader)

	cluster.Spec.ReadReplicas.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, cluster))
	f.failReplicaPatch(t, reader.Name)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	f.raft.readers = 1
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	markDepartingPodUnavailable(t, f.operator, reader, true)

	// A new voter reduction must not get ahead of the interrupted reader write.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, cluster))
	before := f.raft.configReads
	voters := f.reconcile(t)
	require.Empty(t, f.raft.steps)
	require.EqualValues(t, 5, *voters.Spec.Replicas)
	require.Equal(t, 2, f.raft.configReads-before)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	recovered := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, recovered))
	want := reader.Spec.DeepCopy()
	*want.Replicas = 1
	require.Equal(t, *want, recovered.Spec)
}

func TestFrozenVoterRefreshBeforeReadScaleDown(t *testing.T) {
	t.Run("reduce readers", func(t *testing.T) { testFrozenVoterRefreshBeforeReadScaleDown(t, false) })
	t.Run("disable readers after restart", func(t *testing.T) { testFrozenVoterRefreshBeforeReadScaleDown(t, true) })
}

func testFrozenVoterRefreshBeforeReadScaleDown(t *testing.T, disableReaders bool) {
	t.Helper()
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	if disableReaders {
		cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-11T12:00:00Z"}
	}
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	frozen := publishFrozenVoterUpgrade(t, f)
	original := f.reportReadyReadPool(t)
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKeyFromObject(original)

	cluster.Spec.Replicas = 3
	cluster.Spec.ReadReplicas.Replicas = 1
	if disableReaders {
		require.Equal(t, cluster.Spec.Runtime.RestartAt, original.Spec.Template.Annotations[constants.AnnotationRestartAt])
		require.Empty(t, frozen.Spec.Template.Annotations[constants.AnnotationRestartAt])
		cluster.Spec.ReadReplicas = nil
	}
	// Neither the conflicting edit nor the successful refresh authorizes a removal.
	for _, config := range []*api.OpenBaoConfiguration{{LogLevel: "debug"}, nil} {
		cluster.Spec.Configuration = config
		require.NoError(t, k8sClient.Update(ctx, cluster))
		got := f.reconcile(t)
		require.Empty(t, reads.steps)
		require.Empty(t, f.raft.steps)
		require.Equal(t, frozen.Spec, got.Spec)
		if config == nil {
			require.Equal(t, strconv.FormatInt(cluster.Generation, 10), got.Annotations[constants.AnnotationClusterGeneration])
		}
		require.NoError(t, k8sClient.Get(ctx, key, reader))
		require.Equal(t, original.Spec, reader.Spec)
	}
	for _, size := range []int32{4, 3} {
		got := f.reconcile(t)
		require.Equal(t, size, *got.Spec.Replicas)
		require.Equal(t, frozen.Spec.Template, got.Spec.Template)
		got = f.reconcile(t) // The StatefulSet controller has not observed the decrement.
		require.Equal(t, size, *got.Spec.Replicas)
		require.Empty(t, reads.steps, "keep every read peer until the voter write succeeds")
		require.NoError(t, k8sClient.Get(ctx, key, reader))
		require.Equal(t, original.Spec, reader.Spec)
		got.Status.ObservedGeneration = got.Generation
		got.Status.CurrentReplicas, got.Status.ReadyReplicas, got.Status.Replicas = size, size, size
		require.NoError(t, k8sClient.Status().Update(ctx, got))
		f.raft.voters = int(size)
	}
	f.reconcile(t)
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, f.raft.steps)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.EqualValues(t, 1, *reader.Spec.Replicas)
}

func TestInterruptedReadScaleDownWithFrozenVoters(t *testing.T) {
	for _, tc := range []struct {
		name       string
		readers    int32
		checkpoint bool
	}{
		{"before checkpoint", 2, false},
		{"at checkpoint", 2, true},
		{"further reduction after checkpoint", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			cluster := f.cluster
			cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: tc.readers}
			reads := &readScaleDownRecorder{}
			f.deps.ScaleDown.ReadReplicaRuntime = reads
			publishFrozenVoterUpgrade(t, f)
			reader := f.reportReadyReadPool(t)
			next := tc.readers - 1
			cluster.Spec.ReadReplicas.Replicas = next
			require.NoError(t, k8sClient.Update(ctx, cluster))
			f.reconcile(t) // Revalidate the voter publication at the new generation.
			require.Empty(t, reads.steps)
			f.failReplicaPatch(t, reader.Name)
			require.Equal(t, [][2]int32{{tc.readers, next}}, reads.steps)
			f.raft.readers = int(next)
			frozen := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), frozen))
			require.NotEqual(t, frozen.Status.CurrentRevision, frozen.Status.UpdateRevision)
			require.EqualValues(t, 3, *frozen.Spec.UpdateStrategy.RollingUpdate.Partition)
			if tc.checkpoint {
				publication, ok := (&workload.Manager{}).ObserveVoterUpgrade(cluster, frozen)
				require.True(t, ok)
				id := upgrade.NewRollingPublicationID(cluster, frozen, publication, "first-attempt", upgrade.DefaultPodReadyTimeout)
				require.NotEmpty(t, id)
				updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
					core.SetUpgradeStarted(s, scaleDownInitialVersion, scaleDownTargetVersion, 3)
					s.Upgrade.ExecutionID = id
				})
			}
			key := client.ObjectKeyFromObject(reader)
			require.NoError(t, k8sClient.Get(ctx, key, reader))
			markDepartingPodUnavailable(t, f.operator, reader, tc.checkpoint)
			if next > 1 {
				// The new request must not skip the interrupted 3-to-2 write.
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				accepted := cluster.Generation
				cluster.Spec.ReadReplicas.Replicas = 1
				require.NoError(t, k8sClient.Update(ctx, cluster))
				require.Equal(t, accepted+1, cluster.Generation)
			}
			want := reader.Spec.DeepCopy()
			*want.Replicas = next
			before := f.raft.configReads
			voters := f.reconcile(t)
			recovered := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, key, recovered))
			require.Equal(t, *want, recovered.Spec)
			require.Equal(t, reader.Annotations, recovered.Annotations)
			require.Equal(t, frozen.ResourceVersion, voters.ResourceVersion)
			require.Equal(t, 2, f.raft.configReads-before)
			require.Equal(t, [][2]int32{{tc.readers, next}}, reads.steps)
			require.Empty(t, f.raft.steps)
		})
	}
}

func TestFrozenVoterWithdrawalAfterReadUpgrade(t *testing.T) {
	t.Run("with scale-down", func(t *testing.T) { testWithdrawalAfterReadUpgrade(t, 5, 3) })
	t.Run("single voter", func(t *testing.T) { testWithdrawalAfterReadUpgrade(t, 1, 1) })
}

func testWithdrawalAfterReadUpgrade(t *testing.T, live, desired int32) {
	t.Helper()
	f := newVoterScaleDownFixture(t, live)
	cluster := f.cluster
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	if live > 1 {
		cluster.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-12-11T12:00:00Z"}
	}
	frozen := publishFrozenVoterUpgrade(t, f)
	original := f.reportReadyReadPool(t)
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKeyFromObject(original)

	cluster.Spec.Replicas = desired
	for _, spec := range []*api.ReadReplicaConfig{cluster.Spec.ReadReplicas, nil} {
		cluster.Spec.ReadReplicas = spec
		f.updateVersion(t, scaleDownInitialVersion)
		got := f.reconcile(t)
		require.Equal(t, frozen.Spec, got.Spec)
		require.Empty(t, f.raft.steps)
		require.Empty(t, reads.steps)
		require.NoError(t, k8sClient.Get(ctx, key, reader))
		require.Equal(t, original.Spec, reader.Spec)
	}
	// Returning to the target must not publish the deferred voter restart.
	cluster.Spec.Replicas, cluster.Spec.ReadReplicas = live, &api.ReadReplicaConfig{Replicas: 1}
	f.updateVersion(t, scaleDownTargetVersion)
	resumed := f.reconcile(t)
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10), resumed.Annotations[constants.AnnotationClusterGeneration])
	require.Equal(t, frozen.Spec.Template, resumed.Spec.Template)
}

// Stop exactly at the prepared count change. An apply failure would exercise
// template publication, which now runs separately from Raft removal.
func (f *voterScaleDownFixture) failReplicaPatch(t *testing.T, name string) {
	t.Helper()
	failure := apierrors.NewServiceUnavailable("injected StatefulSet replica patch failure")
	blocked := f.deps
	blocked.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			sts, ok := obj.(*appsv1.StatefulSet)
			if !ok || sts.Name != name {
				return c.Patch(ctx, obj, patch, opts...)
			}
			payload, err := patch.Data(sts)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"replicas":%d}}`,
				sts.UID, sts.ResourceVersion, *sts.Spec.Replicas-1), string(payload))
			return failure
		},
	})
	_, err := app.NewInfraReconciler(blocked).Reconcile(ctx, logr.Discard(), f.cluster)
	require.ErrorIs(t, err, failure)
}

func (f *voterScaleDownFixture) failStatefulSetApply(t *testing.T, name string) {
	t.Helper()
	f.injectStatefulSetError(t, name, apierrors.NewServiceUnavailable("injected StatefulSet apply failure"), false)
}

func (f *voterScaleDownFixture) injectStatefulSetError(t *testing.T, name string, failure error, commit bool) {
	t.Helper()
	blocked := f.deps
	blocked.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption,
		) error {
			if o, ok := obj.(client.Object); ok && o.GetName() == name &&
				o.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
				if commit {
					if err := c.Apply(ctx, obj, opts...); err != nil {
						return err
					}
				}
				return failure
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	_, err := app.NewInfraReconciler(blocked).Reconcile(ctx, logr.Discard(), f.cluster)
	require.ErrorIs(t, err, failure)
}

func TestFrozenVoterWithdrawalBeforeReadUpgrade(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, k8sClient.Update(ctx, cluster))
	f.original = f.reconcile(t)
	f.original.Status.ObservedGeneration = f.original.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	reader := f.reportReadyReadPool(t)

	// Fail the read publication after the voter template has been frozen.
	f.updateVersion(t, scaleDownTargetVersion)
	f.failStatefulSetApply(t, reader.Name)
	frozen := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), frozen))
	require.Equal(t, scaleDownTargetVersion, frozen.Annotations[constants.AnnotationVoterTemplateVersion])
	reportVoterRollout(t, f.original, frozen, 5, scaleDownInitialVersion)

	f.updateVersion(t, scaleDownInitialVersion)
	require.Equal(t, f.original.Spec.Template, f.reconcile(t).Spec.Template)
	require.Empty(t, f.raft.steps)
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
	f.updateVersion(t, scaleDownInitialVersion)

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
	key := client.ObjectKeyFromObject(cluster)
	reconcile := func() *appsv1.StatefulSet { return f.reconcile(t) }
	published := publishFrozenVoterUpgrade(t, f)
	cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, cluster))
	refreshed := reconcile()
	require.Equal(t, published.Spec, refreshed.Spec)
	require.Empty(t, raft.steps)
	frozen := reconcile()
	require.Equal(t, published.Spec.Template, frozen.Spec.Template)
	require.EqualValues(t, 4, *frozen.Spec.Replicas)
	require.Equal(t, [][2]int32{{5, 4}}, raft.steps)
	require.GreaterOrEqual(t, *frozen.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	raft.voters = 4
	frozen.Status.ObservedGeneration = frozen.Generation
	frozen.Status.CurrentReplicas, frozen.Status.ReadyReplicas, frozen.Status.Replicas = 4, 4, 4
	require.NoError(t, k8sClient.Status().Update(ctx, frozen))

	// Fail the count patch after Raft removed voter 3. The partition
	// must keep the original version frozen throughout recovery.
	f.failReplicaPatch(t, key.Name)
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	raft.voters = 3
	interrupted := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, interrupted))
	require.EqualValues(t, 4, *interrupted.Spec.Replicas)
	require.GreaterOrEqual(t, *interrupted.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	markDepartingPodUnavailable(t, operator, interrupted, terminating)

	resumed := reconcile()
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	expected := interrupted.Spec.DeepCopy()
	*expected.Replicas = 3
	require.Equal(t, *expected, resumed.Spec)
	require.Equal(t, interrupted.Annotations, resumed.Annotations)
	require.Nil(t, cluster.Status.Upgrade)
}

func markDepartingPodUnavailable(t *testing.T, operator client.Client, sts *appsv1.StatefulSet, terminating bool) {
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
