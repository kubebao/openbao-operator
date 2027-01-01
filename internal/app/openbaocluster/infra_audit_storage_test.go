package openbaocluster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestInfraReconcileKeepsMaintenanceCurrentWhenAuditStorageIsBlocked(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "1.2.3")
	const legacyMountPath = "/var/log/openbao/audit"

	for _, tt := range []struct {
		name        string
		mountPath   string
		wantErr     error
		wantContext string
		scalePool   string
	}{
		{"legacy spec", legacyMountPath, portopenbao.ErrAuditFileStorageMountBoundary, "failed to render config.hcl", ""},
		{"retained mount", "", portopenbao.ErrAuditFileStorageMountBoundary, "cannot reuse audit file storage", ""},
		{"requested replacement", "/openbao/audit", workloadsvc.ErrAuditFileStorageStatefulSetRequiresRecreate, "does not include the requested audit file storage", ""},
		{"voter scale down with legacy spec", legacyMountPath, portopenbao.ErrAuditFileStorageMountBoundary, "cannot prepare scale down", constants.LabelValueOpenBaoWorkloadPoolVoter},
		{"voter scale down with retained mount", "", portopenbao.ErrAuditFileStorageMountBoundary, "cannot prepare scale down", constants.LabelValueOpenBaoWorkloadPoolVoter},
		{"read scale down with retained mount", "", portopenbao.ErrAuditFileStorageMountBoundary, "cannot prepare scale down", constants.LabelValueOpenBaoWorkloadPoolReadReplica},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, openbaov1alpha1.AddToScheme(scheme))

			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "audit", Namespace: "default", UID: "cluster-uid"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Profile:  openbaov1alpha1.ProfileDevelopment,
					Version:  "2.6.0",
					Image:    "openbao/openbao:2.6.0",
					Replicas: 1,
					Storage:  openbaov1alpha1.StorageConfig{Size: "10Gi"},
					InitContainer: &openbaov1alpha1.InitContainerConfig{
						Image: "openbao-init:test",
					},
					Network: &openbaov1alpha1.NetworkConfig{
						APIServerCIDR:        "10.43.0.1/32",
						APIServerEndpointIPs: []string{"192.0.2.10"},
					},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.6.0"},
			}
			if tt.mountPath != "" {
				cluster.Spec.AuditFileStorage = &openbaov1alpha1.AuditFileStorageConfig{
					MountPath:         tt.mountPath,
					Mode:              openbaov1alpha1.AuditFileStorageModeExistingPVC,
					ExistingClaimName: "audit-data",
				}
			}
			set := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            cluster.Name,
					Namespace:       cluster.Namespace,
					UID:             "set-uid",
					Labels:          resourceidentity.Labels(cluster),
					Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To(int32(1)),
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: constants.ContainerBao,
							VolumeMounts: []corev1.VolumeMount{{
								Name: constants.VolumeAuditFileStorage, MountPath: legacyMountPath,
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: constants.VolumeAuditFileStorage,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "audit-data"},
							},
						}},
					}},
				},
			}
			if tt.scalePool != "" {
				set.Spec.Replicas = ptr.To(int32(2))
				set.Status = appsv1.StatefulSetStatus{Replicas: 2, CurrentReplicas: 2, ReadyReplicas: 2}
			}
			if tt.scalePool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
				cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}
				set.Name = resourceidentity.ReadReplicaStatefulSetName(cluster)
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "audit-0", Namespace: cluster.Namespace, Labels: resourceidentity.Labels(cluster),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				},
				Spec: set.Spec.Template.Spec,
			}
			unprovenSet := set.DeepCopy()
			unprovenSet.Name, unprovenSet.UID = "other", "other-uid"
			delete(unprovenSet.Annotations, constants.AnnotationOpenBaoOwnerUID)
			otherPod := pod.DeepCopy()
			otherPod.Name = "other-0"
			otherPod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(unprovenSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			unsealKey := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: resourceidentity.UnsealSecretName(cluster), Namespace: cluster.Namespace,
				Annotations: set.Annotations, OwnerReferences: set.OwnerReferences,
			}}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().
				WithObjects(cluster, set, pod, unprovenSet, otherPod, unsealKey).Build()
			scaleDownCalls := 0
			recordScaleDown := func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, string, int32, int32) error {
				scaleDownCalls++
				return nil
			}
			scaleDownRuntime := scaleDownRuntimeStub{removeVoterFunc: recordScaleDown, removeReaderFunc: recordScaleDown}
			r := NewInfraReconciler(InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{Client: k8sClient, Scheme: scheme, OperatorNamespace: "openbao-operator-system"},
				ScaleDown:  InfraScaleDownRuntime{Runtime: scaleDownRuntime, ReadReplicaRuntime: scaleDownRuntime},
			})

			for _, enabled := range []bool{true, false} {
				cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: enabled}
				_, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
				require.Zero(t, scaleDownCalls, "audit validation must precede scale-down preparation")
				require.ErrorIs(t, err, tt.wantErr)
				require.ErrorContains(t, err, tt.wantContext)

				for _, obj := range []client.Object{set, pod, unprovenSet, otherPod} {
					stored := obj.DeepCopyObject().(client.Object)
					require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(obj), stored))
					value, present := stored.GetAnnotations()[constants.AnnotationMaintenance]
					if enabled && (obj == set || obj == pod) {
						require.True(t, present, obj.GetName())
						require.Equal(t, "true", value)
					} else {
						require.False(t, present, obj.GetName())
					}
					switch stored := stored.(type) {
					case *appsv1.StatefulSet:
						require.Equal(t, set.Spec, stored.Spec)
					case *corev1.Pod:
						require.Equal(t, pod.Spec, stored.Spec)
					}
				}
			}
		})
	}
}
