//go:build integration

package integration

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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

func TestVoterUpgradeHoldsPublicationForSnapshot(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	key := client.ObjectKeyFromObject(f.cluster)
	configKey := client.ObjectKey{Namespace: key.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, configKey, original))
	f.cluster.Spec.Replicas = 3
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	f.cluster.Spec.Backup = &api.BackupSchedule{Schedule: "0 0 * * *", JWTAuthRole: "backup",
		Target: api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket}}
	f.cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate, PreUpgradeSnapshot: true}
	f.updateVersion(t, scaleDownTargetVersion)
	requireUnchanged := func() {
		t.Helper()
		current := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, key, current))
		require.Equal(t, f.original.Generation, current.Generation)
		require.Equal(t, f.original.Spec, current.Spec)
		require.Equal(t, f.original.Annotations[constants.AnnotationVoterRolloutTemplate], current.Annotations[constants.AnnotationVoterRolloutTemplate])
		cm := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, configKey, cm))
		require.Equal(t, original.UID, cm.UID)
		require.Equal(t, original.Data, cm.Data)
		require.Empty(t, f.raft.steps)
	}
	// Rebuild on every pass. A candidate is ready for the rolling operation,
	// but no configuration or template can change before approval.
	prepare := func() portworkload.UpgradeCandidate {
		t.Helper()
		var next portworkload.UpgradeCandidate
		require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
		_, err := app.NewInfraReconciler(f.deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), f.cluster)
		require.NoError(t, err)
		require.NotNil(t, next.Publish)
		requireUnchanged()
		return next
	}
	stale := prepare()
	for _, p := range []*api.RollingPreparation{
		nil,
		{PoolUID: string(stale.Voters.UID), TargetHash: "different-workload"},
		{PoolUID: "different-pool", TargetHash: stale.TargetHash},
	} {
		current := f.cluster.DeepCopy()
		current.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
		if p != nil {
			p.Attempt, p.FromVersion, p.TargetVersion = "fixture", current.Status.CurrentVersion, current.Spec.Version
		}
		current.Status.SetRollingPreparation(p)
		_, err := stale.Publish(ctx, logr.Discard(), current)
		require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
		requireUnchanged()
	}
	f.cluster.Spec.Replicas = 5
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	result, err := stale.Publish(ctx, logr.Discard(), f.cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "edited request invalidates earlier preparation")
	stale = prepare()
	current := stale.Voters.DeepCopy()
	current.Status.ReadyReplicas--
	require.NoError(t, k8sClient.Status().Update(ctx, current))
	result, err = stale.Publish(ctx, logr.Discard(), f.cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "changed workload requires reassessment")
	requireUnchanged()
}

// A rolling attempt requires all selected voters before it can call
// Publish. Exercise growth without granting that callback.
func (f *voterScaleDownFixture) beforeUpgrade(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	var next portworkload.UpgradeCandidate
	key := client.ObjectKeyFromObject(f.cluster)
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	_, err := app.NewInfraReconciler(f.deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), f.cluster)
	require.NoError(t, err)
	require.Nil(t, next.Publish, "the operation cannot authorize its own growth prerequisite")
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, sts))
	return sts
}

func TestGrowthOnServingVersion(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	f.cluster.Spec.Replicas = 5
	f.updateVersion(t, scaleDownTargetVersion)
	grown := f.beforeUpgrade(t)
	want := f.original.Spec.DeepCopy()
	*want.Replicas = 5
	require.Equal(t, *want, grown.Spec, "only the count can change before new voters join")
	require.Equal(t, f.original.Annotations[constants.AnnotationVoterRolloutTemplate], grown.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec, "unobserved growth cannot publish a version")
	require.Empty(t, f.raft.steps)
}

func TestGrowthRepairsServingConfig(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, original))
	require.NoError(t, f.operator.Delete(ctx, original))
	f.original.Status.ReadyReplicas--
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	f.cluster.Spec.Replicas = 5
	f.updateVersion(t, scaleDownTargetVersion)
	require.Equal(t, f.original.Spec, f.beforeUpgrade(t).Spec, "observe the repair before adding voters")
	recovered := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, recovered))
	require.NotEqual(t, original.UID, recovered.UID)
	require.Equal(t, original.Data, recovered.Data)
	require.Equal(t, f.original.Spec, f.beforeUpgrade(t).Spec, "wait for the voter that lost the configuration")
	f.original.Status.ReadyReplicas++
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	require.EqualValues(t, 5, *f.beforeUpgrade(t).Spec.Replicas)
}

// OrderedReady cannot create the fifth claim while the fourth voter is
// waiting for its mount. Serving repair must precede both waits.
func TestGrowthRepairsServingMountAfterCountWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		requested int32
		joined    int
		sameImage bool
	}{
		{"version", 5, 4, false},
		{"same image", 5, 4, true},
		{"additional growth", 7, 4, false},
		{"cancel before join", 3, 3, false},
		{"cancel after join", 3, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			createVoterPodsFrom(t, f.original, f.original, 0, scaleDownInitialVersion)
			f.cluster.Spec.Replicas = 5
			if tc.sameImage {
				f.cluster.Spec.Version = "v" + scaleDownInitialVersion
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			} else {
				f.updateVersion(t, scaleDownTargetVersion)
			}
			grown := f.beforeUpgrade(t)
			require.EqualValues(t, 5, *grown.Spec.Replicas)
			require.Equal(t, f.original.Spec.Template.Spec.Containers[0].Image, grown.Spec.Template.Spec.Containers[0].Image)
			f.observeGrowth(t, grown, 3, 4)
			key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
			cm := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, key, cm))
			want := cm.DeepCopy()
			require.Len(t, want.Data, 1)
			cm.Data = nil
			require.NoError(t, f.operator.Update(ctx, cm))
			pod := &corev1.Pod{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: grown.Name + "-3"}, pod))
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			grown.Status.ReadyReplicas = 3
			grown.Status.UpdatedReplicas = 4
			require.NoError(t, k8sClient.Status().Update(ctx, grown))
			f.raft.voters = tc.joined
			if tc.requested != 5 {
				f.cluster.Spec.Replicas = tc.requested
				f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "warn"}
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
				require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
				require.NoError(t, k8sClient.Get(ctx, key, cm))
				require.Empty(t, cm.Data, "a different render cannot replace the serving key")
				f.cluster.Spec.Configuration = nil
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			}
			require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
			got := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, key, got))
			require.Equal(t, want.Data, got.Data, "restore the mount before waiting for the fifth voter")
			require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec, "repair alone does not grant publication")
			pod.Status.Conditions[0].Status = corev1.ConditionTrue
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			grown.Status.UpdatedReplicas = 5
			f.observeGrowth(t, grown, 4, 5)
			if tc.requested <= 5 && !tc.sameImage {
				published := f.reconcile(t)
				require.Equal(t, f.cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
				require.EqualValues(t, 5, portworkload.VoterPartition(published))
			}
			require.Empty(t, f.raft.steps)
		})
	}
}

func TestGrowthRequiresRetainedConfig(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, original))
	require.Len(t, original.Data, 1)
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	frozen := publishFrozenVoterUpgrade(t, f)
	cm := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	for filename := range original.Data {
		delete(cm.Data, filename)
	}
	require.NotEmpty(t, cm.Data, "keep the target key")
	require.NoError(t, f.operator.Update(ctx, cm))
	f.cluster.Spec.Replicas = 5
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	require.Equal(t, frozen.Spec, f.beforeUpgrade(t).Spec, "the new voters would mount the missing serving key")
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	for filename, content := range original.Data {
		cm.Data[filename] = content
	}
	require.NoError(t, f.operator.Update(ctx, cm))
	held := f.beforeUpgrade(t)
	require.EqualValues(t, 5, portworkload.VoterPartition(held))
	require.EqualValues(t, 3, *held.Spec.Replicas)
}

// growFrozenVoters stops after the count write, before the next
// reconciliation can bind the expanded population to an attempt.
func growFrozenVoters(t *testing.T, initial int32, version string) (*voterScaleDownFixture, *appsv1.StatefulSet) {
	t.Helper()
	f := newVoterScaleDownFixtureWithSetup(t, initial, func(c *api.OpenBaoCluster) { c.Spec.Image = "" })
	f.cluster.Spec.Version = version
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	frozen := f.reconcile(t)
	require.Equal(t, initial, portworkload.VoterPartition(frozen))
	reportVoterRollout(t, f.original, frozen, initial, scaleDownInitialVersion)
	return f, f.growUnderPartition(t, frozen)
}

func (f *voterScaleDownFixture) growUnderPartition(t *testing.T, frozen *appsv1.StatefulSet) *appsv1.StatefulSet {
	t.Helper()
	return f.growAndObserve(t, frozen, *frozen.Spec.Replicas+2)
}

func (f *voterScaleDownFixture) growAndObserve(
	t *testing.T, frozen *appsv1.StatefulSet, present int32,
) *appsv1.StatefulSet {
	t.Helper()
	initial := *frozen.Spec.Replicas
	target := initial + 2
	f.cluster.Spec.Replicas = target
	require.NoError(t, k8sClient.Update(ctx, f.cluster))

	// A count edit can land between publication and recording the attempt.
	// Keep every ordinal on the old revision, including the two new voters.
	held := f.beforeUpgrade(t)
	require.EqualValues(t, initial, *held.Spec.Replicas)
	require.EqualValues(t, target, *held.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, frozen.Spec.Template, held.Spec.Template)
	require.Equal(t, held.Spec, f.beforeUpgrade(t).Spec, "wait for the new partition to be observed")
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	grown := f.beforeUpgrade(t)
	require.EqualValues(t, target, *grown.Spec.Replicas)
	require.EqualValues(t, target, *grown.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, frozen.Spec.Template, grown.Spec.Template)

	// A count change invalidates the previous preparation. New voters
	// must join at the serving revision before the attempt can bind.
	f.observeGrowth(t, grown, initial, present)
	return grown
}

func (f *voterScaleDownFixture) observeGrowth(t *testing.T, grown *appsv1.StatefulSet, first, present int32) {
	t.Helper()
	createPoolClaimRange(t, f.cluster, f.cluster.Name, first, present)
	grown.Status.ObservedGeneration = grown.Generation
	grown.Status.Replicas, grown.Status.ReadyReplicas, grown.Status.CurrentReplicas = present, present, present
	require.NoError(t, k8sClient.Status().Update(ctx, grown))
	pods := grown.DeepCopy()
	pods.Spec.Replicas = &present
	createVoterPodsFrom(t, f.original, pods, first, scaleDownInitialVersion)
	f.raft.voters = int(present)
}

func TestWithdrawAfterFrozenGrowth(t *testing.T) {
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, tc := range []struct{ name, version string }{
		{"version", scaleDownTargetVersion},
		{"prefix", "v" + scaleDownInitialVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, grown := growFrozenVoters(t, 1, tc.version)
			f.cluster.Spec.Version = scaleDownInitialVersion
			require.NoError(t, k8sClient.Update(ctx, f.cluster))
			// The StatefulSet can still report all three Ready while one
			// of the new Pods has already lost readiness.
			pod := &corev1.Pod{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: grown.Namespace, Name: grown.Name + "-2"}, pod))
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec, "wait for every retained voter")
			pod.Status.Conditions[0].Status = corev1.ConditionTrue
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			withdrawn := f.beforeUpgrade(t)
			require.Equal(t, f.original.Spec.Template, withdrawn.Spec.Template)
			require.Equal(t, grown.Spec.UpdateStrategy, withdrawn.Spec.UpdateStrategy)
			require.Equal(t, grown.Spec.Replicas, withdrawn.Spec.Replicas)
			require.Empty(t, withdrawn.Annotations[constants.AnnotationVoterTemplateRepair])
			require.Empty(t, f.raft.steps)
		})
	}
}

func TestWithdrawalRestoresServingMountBeforeReadiness(t *testing.T) {
	for _, present := range []int32{2, 3} {
		t.Run(fmt.Sprintf("%d-present", present), func(t *testing.T) { checkWithdrawalRestoresServingMount(t, present) })
	}
}

func checkWithdrawalRestoresServingMount(t *testing.T, present int32) {
	t.Helper()
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	f := newVoterScaleDownFixtureWithSetup(t, 1, func(c *api.OpenBaoCluster) { c.Spec.Image = "" })
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	serving := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, serving))
	require.Len(t, serving.Data, 1)
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	f.cluster.Spec.Version = scaleDownTargetVersion
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	frozen := f.reconcile(t)
	reportVoterRollout(t, f.original, frozen, 1, scaleDownInitialVersion)
	grown := f.growAndObserve(t, frozen, present)
	cm := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	require.Len(t, cm.Data, 2)
	both := cm.DeepCopy()
	for filename := range serving.Data {
		delete(cm.Data, filename)
	}
	require.NoError(t, f.operator.Update(ctx, cm))
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: grown.Name + "-1"}, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	grown.Status.ReadyReplicas--
	require.NoError(t, k8sClient.Status().Update(ctx, grown))
	f.cluster.Spec.Version = scaleDownInitialVersion
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "warn"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	require.Len(t, cm.Data, 1, "an unrelated render cannot restore the serving key")
	f.cluster.Spec.Configuration = nil
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	require.Equal(t, both.Data, cm.Data, "restore only the missing key at the original hash")
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	// OrderedReady can now create the final voter. Only the complete
	// serving population permits the template to change.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(grown), grown))
	if present < 3 {
		require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
	}
	f.observeGrowth(t, grown, present, 3)
	require.Equal(t, f.original.Spec.Template, f.beforeUpgrade(t).Spec.Template)
}

func TestGrowthRepairsFrozenConfigBeforeReadiness(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	frozen := publishFrozenVoterUpgrade(t, f)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, original))
	require.NoError(t, f.operator.Delete(ctx, original))
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: frozen.Name + "-0"}, pod))
	pod.Status.Conditions = nil
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	f.cluster.Spec.Replicas = 5
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	require.Equal(t, frozen.Spec, f.beforeUpgrade(t).Spec)
	recovered := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, recovered))
	require.NotEqual(t, original.UID, recovered.UID)
	require.Equal(t, original.Data, recovered.Data)
	require.Equal(t, frozen.Spec, f.beforeUpgrade(t).Spec, "the actual Pod is unready despite the stale StatefulSet count")
}

func TestGrowthAfterFrozenVoterPublication(t *testing.T) {
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, initial := range []int32{1, 3} {
		for _, version := range []string{scaleDownTargetVersion, "v" + scaleDownInitialVersion} {
			t.Run(fmt.Sprintf("%d-to-%d-%s", initial, initial+2, version), func(t *testing.T) {
				f, frozen := growFrozenVoters(t, initial, version)
				target := initial + 2
				refreshed := f.reconcile(t)
				if initial == 1 {
					require.NotEmpty(t, refreshed.Annotations[constants.AnnotationVoterRolloutTemplate],
						"restore the multi-voter marker from the exact published template")
					require.Equal(t, target, portworkload.VoterPartition(refreshed))
					refreshed = f.reconcile(t)
				}
				require.Equal(t, target, portworkload.VoterPartition(refreshed))
				require.Equal(t, frozen.Spec.Template, refreshed.Spec.Template)
				require.Empty(t, refreshed.Annotations[constants.AnnotationVoterTemplateRepair])
				refreshed.Status.ObservedGeneration = refreshed.Generation
				require.NoError(t, k8sClient.Status().Update(ctx, refreshed))
				manager := workload.NewManager(f.operator, k8sScheme, "")
				publication, ok := manager.ObserveVoterUpgrade(f.cluster, refreshed)
				require.True(t, ok, "the frozen target must bind to the new generation")
				require.Equal(t, target, publication.Replicas)
				require.Equal(t, f.cluster.Generation, publication.Generation)
				require.Empty(t, f.raft.steps)
			})
		}
	}
}

func TestUpgradeWaitsForCapacity(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	// The retained fifth voter has not reported its capacity yet.
	pvc := &corev1.PersistentVolumeClaim{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: "data-" + f.cluster.Name + "-4"}, pvc))
	pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	f.cluster.Spec.Replicas = 3
	f.updateVersion(t, scaleDownTargetVersion)
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec)
	pvc.Status.Capacity = pvc.Spec.Resources.Requests.DeepCopy()
	pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
		Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue,
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec)
	pvc.Status.Conditions = nil
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	published := f.reconcile(t)
	require.EqualValues(t, 5, *published.Spec.Replicas)
	require.Equal(t, f.cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
	require.Empty(t, f.raft.steps)
}

func TestScaleDownAfterFrozenUpgradePublication(t *testing.T) {
	t.Parallel()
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
			for range 2 {
				applied := f.reconcile(t)
				require.Equal(t, frozen.Spec, applied.Spec)
				require.Empty(t, f.raft.steps, "revalidating the frozen target cannot authorize a removal")
			}
		})
	}
}

func TestReaderWithdrawalRetiresIdentityBeforeDeletion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"removed", "removed with upgrade", "zero"} {
		t.Run(mode, func(t *testing.T) { checkReaderWithdrawal(t, mode) })
	}
}

func checkReaderWithdrawal(t *testing.T, mode string) {
	t.Helper()
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) {
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	})
	c := f.cluster
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	f.raft.readers = 1
	reader := f.reportReadyReadPool(t)
	key := client.ObjectKeyFromObject(reader)
	f.reportSettledPool(t, f.reconcile(t))
	require.NotNil(t, c.Status.Installation().Readers)
	require.Equal(t, string(reader.UID), c.Status.Installation().Readers.StatefulSetUID)
	c.Spec.ReadReplicas = nil
	if mode == "zero" {
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 0}
	}
	if mode == "removed with upgrade" {
		f.updateVersion(t, scaleDownTargetVersion)
	} else {
		require.NoError(t, k8sClient.Update(ctx, c))
	}
	f.reconcile(t)
	require.Equal(t, [][2]int32{{1, 0}}, reads.steps)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.Zero(t, *reader.Spec.Replicas)

	// Simulate StatefulSet scale-down. No controller runs in envtest.
	f.raft.readers = 0
	owner := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: key.Name + "-0"}, pod))
	require.NoError(t, owner.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	claim := &corev1.PersistentVolumeClaim{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: "data-" + key.Name + "-0"}, claim))
	require.NoError(t, owner.Delete(ctx, claim))
	protection := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:pvc-protection-controller")
	require.NoError(t, protection.Get(ctx, client.ObjectKeyFromObject(claim), claim))
	require.Equal(t, []string{"kubernetes.io/pvc-protection"}, claim.Finalizers)
	claim.Finalizers = nil
	require.NoError(t, protection.Update(ctx, claim))
	require.True(t, apierrors.IsNotFound(protection.Get(ctx, client.ObjectKeyFromObject(claim), claim)))
	reader.Status = appsv1.StatefulSetStatus{ObservedGeneration: reader.Generation}
	require.NoError(t, k8sClient.Status().Update(ctx, reader))

	// Lose the first withdrawal write, then persist it and reconcile again.
	_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), c.DeepCopy())
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	f.reconcile(t)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Nil(t, c.Status.Installation().Readers)
	require.NotNil(t, c.Status.Installation().Voters)
	if mode == "zero" {
		// Deleting the empty StatefulSet must not leave the former UID
		// attached to an installation with no reader claims.
		require.NoError(t, owner.Delete(ctx, reader))
		f.reconcile(t)
		empty := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, key, empty))
		require.Zero(t, *empty.Spec.Replicas)
	} else {
		updated := f.reconcile(t)
		require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.StatefulSet{})))
		if mode == "removed with upgrade" {
			require.Equal(t, f.original.UID, updated.UID)
			require.Equal(t, f.original.Annotations[constants.AnnotationResolvedMainImage], updated.Annotations[constants.AnnotationResolvedMainImage], "deleting drained readers must precede upgrade publication")
			updated = f.reconcile(t)
			require.Equal(t, c.Spec.Image, updated.Annotations[constants.AnnotationResolvedMainImage])
			require.Equal(t, [][2]int32{{1, 0}}, reads.steps)
			return
		}
	}

	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, k8sClient.Update(ctx, c))
	f.reconcile(t)
	fresh := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, fresh))
	require.NotEqual(t, reader.UID, fresh.UID)
	require.EqualValues(t, 1, *fresh.Spec.Replicas)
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
	createPoolClaimRange(t, cluster, reader.Name, 0, *reader.Spec.Replicas)
	f.reportSettledPool(t, reader)
	return reader
}

func (f *voterScaleDownFixture) reportSettledPool(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	reportVoterRollout(t, sts, sts, 0, f.cluster.Spec.Version)
	sts.Status.CurrentRevision, sts.Status.CurrentReplicas = sts.Status.UpdateRevision, *sts.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

// Apply a reader-only change. Old Pods can stay Ready and registered until
// the StatefulSet controller replaces them.
func TestReadReplicaTemplateAdoption(t *testing.T) {
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) { c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1} })
	c := f.cluster
	f.reportSettledPool(t, f.original)
	pool := f.reportReadyReadPool(t)
	f.raft.readers = 1
	check := func(want metav1.ConditionStatus) {
		t.Helper()
		report := c.DeepCopy()
		sources := app.StatusDependencies{Reader: f.operator, PoolReader: f.operator}
		state, err := sources.GatherState(ctx, logr.Discard(), report)
		require.NoError(t, err)
		app.ApplyStatusPolicy(logr.Discard(), app.StatusPolicyInput{Cluster: report, Original: c, State: state, Now: metav1.Now()})
		for k, status := range map[api.ConditionType]metav1.ConditionStatus{
			api.ConditionReadReplicasReady: metav1.ConditionTrue, api.ConditionReadReplicaTemplateCurrent: want} {
			got := meta.FindStatusCondition(report.Status.Conditions, string(k))
			require.NotNil(t, got)
			require.Equal(t, c.Generation, got.ObservedGeneration)
			require.Equal(t, status, got.Status, "%s: %s", k, got.Message)
		}
	}
	check(metav1.ConditionTrue)
	c.Spec.ReadReplicas.Template = &api.ReadReplicaTemplateConfig{Metadata: &api.PodMetadataConfig{Labels: map[string]string{"pool-edit": "changed"}}}
	require.NoError(t, k8sClient.Update(ctx, c))
	check(metav1.ConditionFalse)
	f.reconcile(t)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool))
	require.Equal(t, "changed", pool.Spec.Template.Labels["pool-edit"])
	pool.Status.ObservedGeneration = pool.Generation
	pool.Status.UpdatedReplicas = 0
	pool.Status.UpdateRevision = "edited"
	require.NoError(t, k8sClient.Status().Update(ctx, pool))
	check(metav1.ConditionFalse)

	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: pool.Name + "-0"}, pod))
	stsClient := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	require.NoError(t, stsClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	reportVoterRolloutRevision(t, pool, pool, 0, c.Spec.Version, "edited")
	pool.Status.CurrentRevision, pool.Status.CurrentReplicas = pool.Status.UpdateRevision, 1
	require.NoError(t, k8sClient.Status().Update(ctx, pool))
	check(metav1.ConditionTrue)
}

func TestReaderRegistrationDuringVoterReduction(t *testing.T) {
	f := newVoterScaleDownFixtureWithSetup(t, 5, func(c *api.OpenBaoCluster) {
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	})
	f.reportSettledPool(t, f.original)
	reader := f.reportReadyReadPool(t)
	f.raft.readers = 2
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	c := f.cluster
	// The public report describes requested readers only.
	c.Spec.ReadReplicas.Replicas = 1
	c.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, c))
	updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
		one := int32(1)
		s.ReadReplicas = &api.ReadReplicaStatus{DesiredReplicas: one, ReadyReplicas: &one, RegisteredReplicas: &one}
	})
	// Report the first voter decrement. Leave the second one pending.
	voters := f.reconcile(t)
	require.EqualValues(t, 4, *voters.Spec.Replicas)
	f.raft.voters = 4
	voters.Status.ObservedGeneration = voters.Generation
	voters.Status.Replicas, voters.Status.ReadyReplicas, voters.Status.UpdatedReplicas, voters.Status.CurrentReplicas = 4, 4, 4, 4
	require.NoError(t, k8sClient.Status().Update(ctx, voters))
	voters = f.reconcile(t)
	require.EqualValues(t, 3, *voters.Spec.Replicas)
	f.raft.voters = 3
	require.EqualValues(t, 4, voters.Status.Replicas)
	f.reconcile(t)
	require.Empty(t, reads.steps)
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ServiceAccountName(c) + "-role"}
	role := &rbacv1.Role{}
	require.NoError(t, k8sClient.Get(ctx, key, role))
	for _, rule := range role.Rules {
		if slices.Contains(rule.Resources, "pods") && slices.Contains(rule.Verbs, "patch") {
			require.Contains(t, rule.Verbs, "update")
			require.Contains(t, rule.ResourceNames, voters.Name+"-3")
			require.Contains(t, rule.ResourceNames, reader.Name+"-1")
			require.NotContains(t, rule.ResourceNames, reader.Name+"-2")
			return
		}
	}
	t.Fatal("missing pod registration rule")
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
	t.Parallel()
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
	// The voters keep their full partition while the reader pool converges.
	got := f.reconcile(t)
	require.Empty(t, f.raft.steps)
	require.Equal(t, frozen.Spec, got.Spec)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.EqualValues(t, 1, *reader.Spec.Replicas)
}

func TestInterruptedReadScaleDownWithFrozenVoters(t *testing.T) {
	t.Parallel()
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
					s.Upgrade = core.NewUpgradeProgress(scaleDownInitialVersion, scaleDownTargetVersion, 3)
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
	t.Parallel()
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
	err := reconcilePreparedPools(blocked, f.cluster)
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
	err := reconcilePreparedPools(blocked, f.cluster)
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
	t.Parallel()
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
	t.Parallel()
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
	reconcile := func() *appsv1.StatefulSet { return f.reconcile(t) }
	published := publishFrozenVoterUpgrade(t, f)
	cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, cluster))
	refreshed := reconcile()
	require.Equal(t, published.Spec, refreshed.Spec)
	require.Empty(t, raft.steps)
	// A previous version could remove a peer while B was frozen, then
	// stop before it could patch the count. Only finish that decrement.
	raft.voters = 4
	interrupted := reconcile()
	require.Equal(t, published.Spec, interrupted.Spec, "a ready Pod is insufficient proof during a revision change")
	markDepartingPodUnavailable(t, operator, interrupted, terminating)

	resumed := reconcile()
	require.Empty(t, raft.steps)
	expected := interrupted.Spec.DeepCopy()
	*expected.Replicas = 4
	require.Equal(t, *expected, resumed.Spec)
	require.Equal(t, interrupted.Annotations, resumed.Annotations)
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, *expected, reconcile().Spec, "observe the count patch before starting the next step")
}

func TestInterruptedDecrementPrecedesMountRepair(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	f.reportSettledPool(t, f.original)
	f.cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failReplicaPatch(t, f.original.Name)
	f.raft.voters = 4
	f.updateVersion(t, scaleDownTargetVersion)
	markDepartingPodUnavailable(t, f.operator, f.original, false)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	cm := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	require.NoError(t, f.operator.Delete(ctx, cm))
	expected := f.original.Spec.DeepCopy()
	*expected.Replicas = 4
	require.Equal(t, *expected, f.beforeUpgrade(t).Spec)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, cm)), "an interrupted decrement changes only the replica count")
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
}

func TestVoterUpgradeRecoversPreviousReduction(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	f.reportSettledPool(t, f.original)
	// Interrupt the count write on A. The StatefulSet still reports five
	// ready Pods when the request to upgrade arrives.
	f.cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failReplicaPatch(t, f.original.Name)
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
	f.updateVersion(t, scaleDownTargetVersion)
	f.raft.voters = 3
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec, "two missing peers cannot establish the decrement")
	f.raft.voters = 4
	got := f.reconcile(t)
	expected := f.original.Spec.DeepCopy()
	*expected.Replicas = 4
	require.Equal(t, *expected, got.Spec)
	require.Equal(t, f.original.Annotations, got.Annotations)
	require.Equal(t, *expected, f.reconcile(t).Spec)

	got.Status.ObservedGeneration = got.Generation
	got.Status.Replicas, got.Status.ReadyReplicas, got.Status.CurrentReplicas, got.Status.UpdatedReplicas = 4, 4, 4, 4
	require.NoError(t, k8sClient.Status().Update(ctx, got))
	upgrade := f.reconcile(t)
	require.EqualValues(t, 4, *upgrade.Spec.Replicas)
	require.EqualValues(t, 4, *upgrade.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, scaleDownTargetVersion, upgrade.Annotations[constants.AnnotationVoterTemplateVersion])
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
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
