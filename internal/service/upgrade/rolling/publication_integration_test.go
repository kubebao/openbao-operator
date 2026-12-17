//go:build integration

package rolling

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func newRollingTestAPI(t *testing.T) client.WithWatch {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := newRollingEventTestScheme(t)
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return live
}

func publishAcceptedVoters(t *testing.T, workload *workloadsvc.Manager, cluster *api.OpenBaoCluster) error {
	t.Helper()
	return workload.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "fixture", workloadsvc.StatefulSetSpec{
		Name: portworkload.StableVoterStatefulSetName(cluster), Revision: portworkload.StableVoterRevision(cluster),
		Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: cluster.Spec.Replicas, Image: cluster.Spec.Image,
	})
}

func publishInitialVoters(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	return publishInitialVoterRevision(t, live, workload, ns, initial, "")
}

func publishInitialVoterRevision(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32, revision string,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, live.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	require.NoError(t, live.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns}}))
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: ns}, Spec: api.OpenBaoClusterSpec{
		Version: "2.7.1", Image: "openbao/openbao:2.7.1", Replicas: initial, Profile: api.ProfileDevelopment,
		ControllerJWTMode: api.ControllerJWTModeTarget, Storage: api.StorageConfig{Size: "10Gi"},
		InitContainer: &api.InitContainerConfig{Image: "openbao/openbao-init:latest"},
		TLS:           api.TLSConfig{Enabled: true, RotationPeriod: "720h"}, Upgrade: &api.UpgradeConfig{JWTAuthRole: "upgrade"},
	}}
	require.NoError(t, live.Create(ctx, cluster))
	for _, name := range []string{resourceidentity.TLSServerSecretName(cluster), cluster.Name + constants.SuffixTLSCA} {
		require.NoError(t, live.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: map[string][]byte{"ca.crt": []byte("test-ca")},
		}))
	}
	cluster.Status.Initialized, cluster.Status.CurrentVersion = true, cluster.Spec.Version
	if revision != "" {
		cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: revision}
		cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	}
	require.NoError(t, live.Status().Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}
	sts := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, sts))
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: oldRaftRevision, UpdateRevision: oldRaftRevision,
		Replicas: initial, ReadyReplicas: initial, CurrentReplicas: initial, UpdatedReplicas: initial,
	}
	require.NoError(t, live.Status().Update(ctx, sts))
	return cluster, sts
}

func publishRollingUpgrade(
	t *testing.T, live client.Client, workload *workloadsvc.Manager, ns string, initial int32,
) (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	t.Helper()
	ctx := t.Context()
	cluster, sts := publishInitialVoters(t, live, workload, ns, initial)
	key := client.ObjectKeyFromObject(sts)
	cluster.Spec.Replicas = 3
	cluster.Spec.Version, cluster.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, strconv.FormatInt(cluster.Generation, 10), sts.Annotations[constants.AnnotationClusterGeneration])
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = 3, 3, 3
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
	require.NoError(t, live.Status().Update(ctx, sts))
	return cluster, sts
}

func createRollingVoter(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, ordinal int, revision string) {
	t.Helper()
	ctx := t.Context()
	pod := readyRollingTestPod(cluster, ordinal, ordinal == 0)
	pod.Name = sts.Name + "-" + strconv.Itoa(ordinal)
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	pod.Labels[appsv1.StatefulSetRevisionLabel] = revision
	container := corev1.Container{Name: constants.ContainerBao, Image: "openbao/openbao:2.7.1"}
	if revision != oldRaftRevision {
		container.Image = cluster.Spec.Image
		container.StartupProbe = sts.Spec.Template.Spec.Containers[0].StartupProbe.DeepCopy()
	}
	pod.Spec.Containers = []corev1.Container{container}
	status := pod.Status
	require.NoError(t, live.Create(ctx, pod))
	pod.Status = status
	require.NoError(t, live.Status().Update(ctx, pod))
}

func completeRollingSnapshot(t *testing.T, live client.Client, job *batchv1.Job) {
	t.Helper()
	now := metav1.Now()
	start := ptr.Deref(job.Status.StartTime, now)
	job.Status = batchv1.JobStatus{Succeeded: 1, StartTime: &start, CompletionTime: &now, Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}}
	require.NoError(t, live.Status().Update(t.Context(), job))
}

func testRollingSnapshotGeneration(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx := t.Context()
	_, _, _, observer := rollingRaftFixture(t, 3)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	cluster, sts := publishRollingUpgrade(t, live, workload, "rolling-snapshot-generation", 3)
	for i := range 3 {
		createRollingVoter(t, live, cluster, sts, i, oldRaftRevision)
	}
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
	cluster.Spec.Backup.Schedule = "0 0 * * *"
	key := client.ObjectKeyFromObject(cluster)
	reconcile := func() {
		t.Helper()
		runtime := backup.NewUpgradeStrategyRuntime(live, live.Scheme())
		manager := newManagerWithClientFactory(live, live.Scheme(), runtime, rollingTestClientFactory(), nil).
			WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		result, err := manager.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		require.False(t, result.SnapshotCleanupPending)
		require.NoError(t, live.Get(ctx, key, cluster))
		require.NoError(t, live.Get(ctx, key, sts))
	}
	updateAndWaitForSnapshot := func() *batchv1.Job {
		t.Helper()
		require.NoError(t, live.Update(ctx, cluster))
		require.NoError(t, publishAcceptedVoters(t, workload, cluster))
		reconcile()
		require.Nil(t, cluster.Status.Upgrade)
		require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		job := &batchv1.Job{}
		name := snapshotJobPrefix(cluster) + strconv.FormatInt(cluster.Generation, 10)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, job))
		require.Nil(t, job.Spec.ActiveDeadlineSeconds)
		return job
	}

	first := updateAndWaitForSnapshot()
	now := metav1.Now()
	first.Status = batchv1.JobStatus{Active: 1, StartTime: &now}
	require.NoError(t, live.Status().Update(ctx, first))

	// A label changes the resource version but leaves the snapshot request intact.
	cluster.Labels = map[string]string{"team": "platform"}
	same := updateAndWaitForSnapshot()
	require.Equal(t, first.UID, same.UID)

	cluster.Spec.Backup.Schedule = "0 1 * * *"
	current := updateAndWaitForSnapshot()
	require.NotEqual(t, first.Name, current.Name)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(first), first))
	require.Equal(t, ptr.To(int64(1)), first.Spec.ActiveDeadlineSeconds)

	// The old worker can report success before Kubernetes enforces the deadline.
	completeRollingSnapshot(t, live, first)
	reconcile()
	require.Nil(t, cluster.Status.Upgrade)
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	completeRollingSnapshot(t, live, current)
	reconcile()
	require.NotNil(t, cluster.Status.Upgrade)
	require.Equal(t, "2.7.2", cluster.Status.Upgrade.TargetVersion)
	require.NotEmpty(t, cluster.Status.Upgrade.ExecutionID)
}

func TestRollingSnapshotPublication(t *testing.T) {
	live := newRollingTestAPI(t)
	t.Run("a schedule edit replaces a running snapshot for the same target", func(t *testing.T) {
		testRollingSnapshotGeneration(t, live)
	})
	t.Run("pinning the published digest preserves the snapshot requirement", func(t *testing.T) {
		testPinnedLegacyVoterSnapshot(t, live)
	})
}

func testPinnedLegacyVoterSnapshot(t *testing.T, live client.WithWatch) {
	t.Helper()
	for _, tc := range []struct {
		name                          string
		voters                        int32
		interrupt, retained, withdraw bool
		revision                      string
	}{
		{name: "single", voters: 1},
		{name: "multi", voters: 3},
		{name: "lock", voters: 3, interrupt: true},
		{name: "retained", voters: 3, interrupt: true, retained: true},
		{name: "promoted", voters: 3, interrupt: true, retained: true, revision: "blue"},
		{name: "withdraw", voters: 3, interrupt: true, retained: true, withdraw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, logger := t.Context(), logr.Discard()
			_, _, _, observer := rollingRaftFixture(t, 3)
			workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
			initial := tc.voters
			if tc.retained && tc.revision == "" {
				initial = 1
			}
			cluster, sts := publishInitialVoterRevision(t, live, workload, "rolling-legacy-pin-"+tc.name, initial, tc.revision)
			key := client.ObjectKeyFromObject(sts)
			original := "openbao/openbao@sha256:" + strings.Repeat("a", 64)
			target := "openbao/openbao@sha256:" + strings.Repeat("b", 64)

			publishLegacyVoterDigest(t, live, cluster, sts, original)
			if tc.retained {
				if tc.revision != "" {
					sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
				} else {
					cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle}
					cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
					require.NoError(t, live.Status().Update(ctx, cluster))
					sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(initial)
				}
				require.NoError(t, live.Update(ctx, sts))
				sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, "promoted", 0
				require.NoError(t, live.Status().Update(ctx, sts))
				cluster.Spec.Replicas = tc.voters
			}
			cluster.Spec.Image = ""
			cluster.Spec.Upgrade.PreUpgradeSnapshot = true
			cluster.Spec.Backup = newPreUpgradeSnapshotCluster().Spec.Backup
			cluster.Spec.Backup.Schedule = "0 0 * * *"
			require.NoError(t, live.Update(ctx, cluster))
			spec := workloadsvc.StatefulSetSpec{
				Name: sts.Name, Revision: tc.revision, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: tc.voters, Image: target,
			}
			if tc.interrupt {
				writer := losePartitionResponse(live, sts)
				first := workloadsvc.NewManager(writer, live.Scheme(), "")
				require.ErrorIs(t, first.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec), context.Canceled)
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, !tc.retained, portworkload.HasVoterPrefixHold(sts))
				require.Equal(t, original, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
				require.Equal(t, tc.voters, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.Equal(t, initial, *sts.Spec.Replicas)
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
			} else {
				require.NoError(t, workload.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
				sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = updatedRaftRevision, 0
			}
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, live.Status().Update(ctx, sts))

			if tc.withdraw {
				cluster.Spec.Image = original
				require.NoError(t, live.Update(ctx, cluster))
				writer := conflictDigestCleanup(t, live, sts)
				first := workloadsvc.NewManager(writer, live.Scheme(), "").WithRaftMembershipReader(observer)
				require.True(t, apierrors.IsConflict(publishAcceptedVoters(t, first, cluster)))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
				require.NoError(t, publishAcceptedVoters(t, workload, cluster))
				require.NoError(t, live.Get(ctx, key, sts))
				require.Equal(t, original, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
				require.Equal(t, initial, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.False(t, portworkload.HasVoterPrefixHold(sts))
				require.NotContains(t, sts.Annotations, constants.AnnotationVoterDigestSource)
				return
			}

			// Pin the target before AdminOps has recorded the upgrade.
			cluster.Spec.Image = target
			if tc.revision != "" {
				// A second template edit must stay behind the snapshot.
				cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 179}}
			}
			require.NoError(t, live.Update(ctx, cluster))
			require.NoError(t, publishAcceptedVoters(t, workload, cluster))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
			require.Empty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])
			require.Equal(t, target, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
			require.Equal(t, original, sts.Annotations[constants.AnnotationVoterDigestSource])
			require.Equal(t, strconv.FormatInt(cluster.Generation, 10), sts.Annotations[constants.AnnotationClusterGeneration])
			require.Equal(t, tc.voters, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			if tc.retained {
				require.False(t, portworkload.HasVoterPrefixHold(sts))
				require.Equal(t, tc.voters, *sts.Spec.Replicas)
				createLegacyVoters(t, live, cluster, sts, original, initial)
				sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = tc.voters, tc.voters, tc.voters
			}
			sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, updatedRaftRevision, 0
			require.NoError(t, live.Status().Update(ctx, sts))
			confirmPinnedSnapshot(t, live, workload, cluster, sts)
		})
	}
}

func publishLegacyVoterDigest(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, original string) {
	t.Helper()
	ctx := t.Context()
	// The previous controller recorded the digest but not the original tag.
	delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
	sts.Annotations[constants.AnnotationResolvedMainImage] = original
	sts.Spec.Template.Spec.Containers[0].Image = original
	require.NoError(t, live.Update(ctx, sts))
	sts.Status.ObservedGeneration = sts.Generation
	require.NoError(t, live.Status().Update(ctx, sts))
	createLegacyVoters(t, live, cluster, sts, original, 0)
}

func createLegacyVoters(t *testing.T, live client.Client, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, image string, start int32) {
	t.Helper()
	ctx := t.Context()
	for ordinal := int(start); ordinal < int(cluster.Spec.Replicas); ordinal++ {
		createRollingVoter(t, live, cluster, sts, ordinal, oldRaftRevision)
		pod := &corev1.Pod{}
		name := sts.Name + "-" + strconv.Itoa(ordinal)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, pod))
		pod.Spec.Containers[0].Image = image
		require.NoError(t, live.Update(ctx, pod))
	}
}

// Race the cleanup after the template commits. The retry must observe the
// new resource version and preserve the retained partition.
func conflictDigestCleanup(t *testing.T, live client.WithWatch, sts *appsv1.StatefulSet) client.WithWatch {
	t.Helper()
	return interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetUID() == sts.UID && obj.GetAnnotations()[constants.AnnotationVoterDigestSource] == "" {
				current := &appsv1.StatefulSet{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), current))
				require.Equal(t, int32(3), *current.Spec.Replicas)
				current.Status.ObservedGeneration = current.Generation
				require.NoError(t, c.Status().Update(ctx, current))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
}

// Commit the partition but lose the response before the template write.
func losePartitionResponse(live client.WithWatch, sts *appsv1.StatefulSet) client.WithWatch {
	return interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if obj.GetUID() == sts.UID {
				return context.Canceled
			}
			return nil
		},
	})
}

func confirmPinnedSnapshot(
	t *testing.T, live client.WithWatch, workload *workloadsvc.Manager, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	key := client.ObjectKeyFromObject(sts)
	manager := newManagerWithClientFactory(live, live.Scheme(), backup.NewUpgradeStrategyRuntime(live, live.Scheme()), rollingTestClientFactory(), nil).
		WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	_, err := manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Upgrade)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, cluster.Spec.Replicas, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	job := &batchv1.Job{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: manager.backupJobName(cluster)}, job))
	completeRollingSnapshot(t, live, job)
	_, err = manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade)
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
}
