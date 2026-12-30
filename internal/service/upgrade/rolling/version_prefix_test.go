package rolling

import (
	"fmt"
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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestVersionPrefixSnapshotHandoff(t *testing.T) {
	for _, tc := range []struct {
		name          string
		voters        int32
		partition     int32
		changed       bool
		retained      bool
		legacyDigest  bool
		wantSnapshots int
	}{
		{name: "legacy digest change", voters: 1, partition: 1, changed: true, legacyDigest: true, wantSnapshots: 1},
		{name: "legacy digest withdrawal", voters: 1, partition: 1, legacyDigest: true},
		{name: "legacy digest change with multiple voters", voters: 3, partition: 3, changed: true, legacyDigest: true, wantSnapshots: 1},
		{name: "unlocked single voter on the same image", voters: 1},
		{name: "single voter locked before controller replacement", voters: 1, partition: 1, wantSnapshots: 1},
		{name: "single voter with changed default tag", voters: 1, partition: 1, changed: true, wantSnapshots: 1},
		{name: "retained single voter on the same image", voters: 1, partition: 1, retained: true},
		{name: "retained single voter on a different image", voters: 1, partition: 1, retained: true, changed: true, wantSnapshots: 1},
		{name: "configuration rollout on the same image", voters: 3, partition: 3},
		{name: "changed tag on the last voter", voters: 3, partition: 3, changed: true, wantSnapshots: 1},
		{name: "same image after handoff", voters: 3, partition: 1, retained: true},
		{name: "changed image after handoff", voters: 3, partition: 3, retained: true, changed: true, wantSnapshots: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newRollingEventTestScheme(t)
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 2
			cluster.Spec.Profile = api.ProfileDevelopment
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			cluster.Spec.Replicas = tc.voters
			if tc.retained {
				cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
				cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted", BlueControllerRevision: "rev-a"}
				cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "promoted", ControllerRevision: "rev-a"})
			}
			desired := constants.GetOpenBaoImage(cluster.Spec.Version)
			original := constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
			if tc.legacyDigest {
				cluster.Spec.Version = cluster.Status.CurrentVersion
				original = fmt.Sprintf("index.docker.io/openbao/openbao@sha256:%064x", 1)
				desired = fmt.Sprintf("index.docker.io/openbao/openbao@sha256:%064x", 2)
			}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: portworkload.StableVoterStatefulSetName(cluster), Namespace: cluster.Namespace, UID: "set",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
					Annotations:     map[string]string{constants.AnnotationClusterGeneration: "2", constants.AnnotationResolvedMainImage: desired},
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To(tc.voters),
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
						Type:          appsv1.RollingUpdateStatefulSetStrategyType,
						RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(tc.partition)},
					},
				},
				Status: appsv1.StatefulSetStatus{ReadyReplicas: tc.voters, Replicas: tc.voters, CurrentRevision: "rev-a", UpdateRevision: "rev-a"},
			}
			if tc.legacyDigest {
				sts.Annotations[constants.AnnotationVoterDigestSource] = original
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			}
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: desired}}
			if tc.retained || (tc.voters > 1 && tc.changed) {
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = portworkload.DeferredVoterTemplatePrefix + fmt.Sprintf("%064x", 1)
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
				sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
				sts.Status.CurrentRevision, sts.Status.UpdateRevision = "rev-a", "rev-b"
			}
			ca := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + constants.SuffixTLSCA, Namespace: cluster.Namespace},
				Data:       map[string][]byte{"ca.crt": []byte("fake-ca")},
			}
			objects := make([]client.Object, 0, 3+int(tc.voters))
			objects = append(objects, cluster, sts, ca)
			for i := range int(tc.voters) {
				pod := readyRollingTestPod(cluster, i, i == 0)
				pod.Name = portworkload.StableVoterPodName(cluster, int32(i))
				pod.Labels[appsv1.StatefulSetPodNameLabel] = pod.Name
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: desired}}
				if tc.changed && (tc.retained || i == int(tc.voters)-1) {
					pod.Spec.Containers[0].Image = original
				}
				adoptRetryResetObjects(cluster, sts, pod)
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objects...).WithStatusSubresource(&api.OpenBaoCluster{}).
				WithReturnManagedFields().WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).Build()
			manager := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil).
				WithAdminOpsStatusMutator(testAdminOpsMutator(c)).WithVoterRolloutGuard(renderingRetryGuard{})
			spec := workloadsvc.StatefulSetSpec{Replicas: tc.voters, Image: desired}
			plan, err := workloadsvc.NewManager(c, scheme, "").AssessVoters(t.Context(), cluster, sts, spec)
			require.NoError(t, err)
			if plan.Upgrade() {
				manager = manager.WithCandidate(publishedCandidate(t, sts))
			}
			_, err = manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			jobs := &batchv1.JobList{}
			require.NoError(t, c.List(t.Context(), jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, tc.wantSnapshots)
			for i := range jobs.Items {
				require.Nil(t, jobs.Items[i].Spec.TTLSecondsAfterFinished)
				container := jobs.Items[i].Spec.Template.Spec.Containers[0]
				require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: sts.Name})
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, tc.partition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "partition must not advance before the snapshot completes")
			require.Nil(t, cluster.Status.Upgrade)
			if tc.wantSnapshots != 0 {
				resumeAfterPrefixSnapshotExpiry(t, c, cluster, &jobs.Items[0])
			}
		})
	}
}

func resumeAfterPrefixSnapshotExpiry(t *testing.T, c client.WithWatch, cluster *api.OpenBaoCluster, job *batchv1.Job) {
	t.Helper()
	ctx := t.Context()
	jobKey := client.ObjectKeyFromObject(job)
	job.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	require.NoError(t, c.Status().Update(ctx, job))
	// Cleanup can run after a stale controller missed the lock acquisition.
	stale := cluster.DeepCopy()
	stale.Status.OperationLock = nil
	require.NoError(t, (&Manager{client: c}).ScheduleSnapshotCleanup(ctx, stale))
	require.NoError(t, c.Get(ctx, jobKey, job))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	reconcile := func() {
		t.Helper()
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		manager := newManagerWithClientFactory(c, c.Scheme(), backup.NewUpgradeStrategyRuntime(c, c.Scheme()), rollingTestClientFactory(), nil).
			WithAdminOpsStatusMutator(testAdminOpsMutator(c)).WithVoterRolloutGuard(renderingRetryGuard{})
		if cluster.Status.Upgrade == nil {
			sts := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts))
			manager = manager.WithCandidate(publishedCandidate(t, sts))
		}
		_, err := manager.Reconcile(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.NotNil(t, cluster.Status.Upgrade)
		require.Equal(t, jobKey.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	}
	reconcile()
	if cluster.Spec.Replicas == 1 && portworkload.StableVoterRevision(cluster) != "" {
		// Model the StatefulSet controller replacing the stale voter.
		pod := readyRollingTestPod(cluster, 0, true)
		pod.Name = portworkload.StableVoterPodName(cluster, 0)
		pod.Labels[appsv1.StatefulSetPodNameLabel] = pod.Name
		pod.Labels[appsv1.StatefulSetRevisionLabel] = "rev-b"
		pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: constants.GetOpenBaoImage(cluster.Spec.Version)}}
		sts := &appsv1.StatefulSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts))
		require.Zero(t, portworkload.VoterPartition(sts))
		old := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), old), "a partition release must not also delete the Pod")
		require.NoError(t, c.Delete(ctx, old))
		adoptRetryResetObjects(cluster, sts, pod)
		pod.UID = "replaced"
		require.NoError(t, c.Create(ctx, pod))
	}
	require.NoError(t, c.Get(ctx, jobKey, job))
	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	require.NoError(t, c.Delete(ctx, job))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, jobKey, &batchv1.Job{})), "Job must be absent before resume")
	reconcile()
	jobs := &batchv1.JobList{}
	require.NoError(t, c.List(ctx, jobs, client.InNamespace(cluster.Namespace)))
	require.Empty(t, jobs.Items, "recreated snapshot after a successful Job expired")
}
