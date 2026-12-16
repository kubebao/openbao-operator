package rolling

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
)

func TestVersionPrefixSnapshotHandoff(t *testing.T) {
	for _, tc := range []struct {
		name          string
		voters        int32
		partition     int32
		changed       bool
		retained      bool
		wantSnapshots int
	}{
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
			}
			desired := constants.GetOpenBaoImage(cluster.Spec.Version)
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
				Status: appsv1.StatefulSetStatus{ReadyReplicas: tc.voters, Replicas: tc.voters},
			}
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: desired}}
			if tc.retained || (tc.voters > 1 && tc.changed) {
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:pending"
			}
			if tc.retained {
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
					pod.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
				}
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objects...).WithStatusSubresource(&api.OpenBaoCluster{}).
				WithReturnManagedFields().Build()
			manager := newManagerWithClientFactory(c, scheme, backup.NewUpgradeStrategyRuntime(c, scheme), rollingTestClientFactory(), nil).
				WithAdminOpsStatusMutator(testAdminOpsMutator(c))
			_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			jobs := &batchv1.JobList{}
			require.NoError(t, c.List(t.Context(), jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, tc.wantSnapshots)
			for i := range jobs.Items {
				container := jobs.Items[i].Spec.Template.Spec.Containers[0]
				require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: sts.Name})
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, tc.partition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "partition must not advance before the snapshot completes")
			require.Nil(t, cluster.Status.Upgrade)
		})
	}
}
