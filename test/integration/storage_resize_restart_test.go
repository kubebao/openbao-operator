//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	clusterapp "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	testopenbao "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
)

func TestStorageResizeRestartRealAPI(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	for _, scenario := range []struct {
		name              string
		reader            bool
		changeAfterProbe  bool
		replaceAfterProbe bool
	}{
		{name: "restart observed voter"},
		{name: "restart observed reader", reader: true},
		{name: "reject changed Pod version", changeAfterProbe: true},
		{name: "preserve a replacement reader", reader: true, replaceAfterProbe: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, "resize")
			cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
				status.Initialized = true
			})

			operator := newControllerClient(t)
			creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
			labels := resourceidentity.Labels(cluster)
			setName := cluster.Name
			if scenario.reader {
				setName = resourceidentity.ReadReplicaStatefulSetName(cluster)
				labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
			}
			pvc := newManagedStatefulSetPVC(namespace, cluster.Name, "data-"+setName+"-0")
			pvc.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			require.NoError(t, creator.Create(ctx, pvc))
			pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
				Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue,
			}}
			require.NoError(t, k8sClient.Status().Update(ctx, pvc))

			spec := corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To(int64(0)),
				Containers: []corev1.Container{{
					Name: constants.ContainerBao, Image: testOpenBaoImage244,
					VolumeMounts: []corev1.VolumeMount{{Name: constants.VolumeData, MountPath: constants.PathData}},
				}},
				Volumes: []corev1.Volume{{
					Name: constants.VolumeData,
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
					},
				}},
			}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: setName, Namespace: namespace, Labels: labels,
					Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")),
					},
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: cluster.Name,
					Selector:    &metav1.LabelSelector{MatchLabels: labels},
					Template:    corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: spec},
				},
			}
			require.NoError(t, operator.Create(ctx, sts))
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: sts.Name + "-0", Namespace: namespace, Labels: labels,
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")),
					},
				},
				Spec: *spec.DeepCopy(),
			}
			replacement := pod.DeepCopy()
			require.NoError(t, creator.Create(ctx, pod))
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			require.NoError(t, k8sClient.Status().Update(ctx, pod))

			deps := clusterapp.StorageResizeRestartDependencies{
				Resources: clusterapp.StorageResourceRuntime{Client: operator, APIReader: operator},
				Pods: clusterapp.StoragePodRuntime{
					ClientForPodFunc: func(
						_ context.Context, _ *openbaov1alpha1.OpenBaoCluster, podName string,
					) (clusterapp.StoragePodClient, error) {
						require.Equal(t, pod.Name, podName)
						return &testopenbao.MockClusterActions{
							IsLeaderFunc: func(ctx context.Context) (bool, error) {
								if scenario.changeAfterProbe {
									updated := pod.DeepCopy()
									updated.Status.Conditions[0].Reason = "ReadinessRechecked"
									require.NoError(t, k8sClient.Status().Update(ctx, updated))
								}
								if scenario.replaceAfterProbe {
									require.NoError(t, operator.Delete(ctx, pod, client.GracePeriodSeconds(0)))
									require.NoError(t, creator.Create(ctx, replacement))
									require.NotEqual(t, pod.UID, replacement.UID)
								}
								return false, nil
							},
						}, nil
					},
				},
			}
			result, err := clusterapp.ReconcileStorageResizeRestart(ctx, logr.Discard(), cluster, deps)
			current := &corev1.Pod{}
			getErr := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), current)
			if scenario.changeAfterProbe || scenario.replaceAfterProbe {
				require.True(t, apierrors.IsConflict(err), "expected delete precondition conflict, got %v", err)
				require.NoError(t, getErr)
				require.True(t, current.DeletionTimestamp.IsZero(), "Pod must not be deleted")
				if scenario.replaceAfterProbe {
					require.Equal(t, replacement.UID, current.UID)
				}
			} else {
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.True(t, apierrors.IsNotFound(getErr), "expected resized Pod to be deleted, got %v", getErr)
			}
		})
	}
}
