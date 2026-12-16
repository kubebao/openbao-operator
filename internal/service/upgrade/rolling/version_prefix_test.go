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
	"github.com/kubebao/openbao-operator/internal/service/backup"
)

func TestVersionPrefixSnapshotHandoff(t *testing.T) {
	for _, tc := range []struct {
		name          string
		voters        int32
		partition     int32
		changed       bool
		wantSnapshots int
	}{
		{"unlocked single voter on the same image", 1, 0, false, 0},
		{"single voter locked before controller replacement", 1, 1, false, 1},
		{"single voter with changed default tag", 1, 1, true, 1},
		{"configuration rollout on the same image", 3, 3, false, 0},
		{"changed tag on the last voter", 3, 3, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newRollingEventTestScheme(t)
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 2
			cluster.Spec.Profile = api.ProfileDevelopment
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			cluster.Spec.Replicas = tc.voters
			desired := constants.GetOpenBaoImage(cluster.Spec.Version)
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: cluster.Name, Namespace: cluster.Namespace, UID: "set",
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
			ca := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + constants.SuffixTLSCA, Namespace: cluster.Namespace},
				Data:       map[string][]byte{"ca.crt": []byte("fake-ca")},
			}
			objects := make([]client.Object, 0, 3+int(tc.voters))
			objects = append(objects, cluster, sts, ca)
			for i := range int(tc.voters) {
				pod := readyRollingTestPod(cluster, i, i == 0)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: desired}}
				if tc.changed && i == int(tc.voters)-1 {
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
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, tc.partition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "partition must not advance before the snapshot completes")
			require.Nil(t, cluster.Status.Upgrade)
		})
	}
}
