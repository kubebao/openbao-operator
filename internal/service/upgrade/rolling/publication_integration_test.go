//go:build integration

package rolling

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func newRollingTestAPI(t *testing.T) client.WithWatch {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := newSchemeWithRBAC()
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return live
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
		TLS:           api.TLSConfig{Enabled: true, RotationPeriod: "720h"}, Upgrade: &api.UpgradeConfig{},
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
		cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: revision})
		cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	}
	require.NoError(t, live.Status().Update(ctx, cluster))
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}
	var claims []metav1.PartialObjectMetadata
	for ordinal := range initial {
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-" + key.Name + "-" + strconv.Itoa(int(ordinal)), Namespace: ns, Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}},
			Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(cluster.Spec.Storage.Size)}}},
		}
		require.NoError(t, live.Create(ctx, claim))
		claims = append(claims, metav1.PartialObjectMetadata{ObjectMeta: claim.ObjectMeta})
	}
	spec := workloadsvc.StatefulSetSpec{Name: key.Name, Revision: portworkload.StableVoterRevision(cluster), Replicas: initial, Image: cluster.Spec.Image}
	cluster.Status.EnsureInstallation().Voters = &api.InstalledPool{StatefulSetUID: "retired", Generation: 1, RequestGeneration: cluster.Generation, RecoveryID: spec.PoolRecoveryID(cluster, "fixture", "", claims)}
	require.NoError(t, live.Status().Update(ctx, cluster))
	require.NoError(t, workload.EnsureStatefulSet(t.Context(), testLogger(), cluster, "fixture", spec))
	sts := &appsv1.StatefulSet{}
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, string(sts.UID), cluster.Status.Installation().Voters.StatefulSetUID)
	require.NoError(t, live.Status().Update(ctx, cluster))
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: oldRaftRevision, UpdateRevision: oldRaftRevision,
		Replicas: initial, ReadyReplicas: initial, CurrentReplicas: initial, UpdatedReplicas: initial,
	}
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
