package openbaocluster

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// An administrator needs a maintenance grant to recreate a pool with the wrong
// key, so a hold must keep the grants current without changing a template.
func TestInfraReconcileKeepsMaintenanceCurrentDuringStaticUnsealHold(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "1.2.3")
	for _, tt := range []struct {
		name string
		ref  *corev1.LocalObjectReference
	}{
		{name: "generated key is missing"},
		{name: "voter mounts a different key", ref: &corev1.LocalObjectReference{Name: "referenced-key"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", UID: "cluster-uid"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Profile: openbaov1alpha1.ProfileDevelopment, Version: "2.6.0", Image: "openbao/openbao:2.6.0", Replicas: 1,
					Storage:       openbaov1alpha1.StorageConfig{Size: "10Gi"},
					InitContainer: &openbaov1alpha1.InitContainerConfig{Image: "openbao-init:test"},
					Network: &openbaov1alpha1.NetworkConfig{
						APIServerCIDR: "10.43.0.1/32", APIServerEndpointIPs: []string{"192.0.2.10"},
					},
					Unseal: &openbaov1alpha1.UnsealConfig{Type: "static", CredentialsSecretRef: tt.ref},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.6.0"},
			}
			generated := resourceidentity.UnsealSecretName(cluster)
			set := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: cluster.Name, Namespace: cluster.Namespace, UID: "set-uid", Labels: resourceidentity.Labels(cluster),
					Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To(int32(1)),
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: constants.ContainerBao}},
						Volumes: []corev1.Volume{{Name: constants.VolumeUnseal, VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: generated},
						}}},
					}},
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "example-0", Namespace: cluster.Namespace, Labels: set.Labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			}, Spec: set.Spec.Template.Spec}
			c := fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().WithObjects(cluster, set, pod).Build()
			r := NewInfraReconciler(InfraDependencies{
				Kubernetes: InfraKubernetesRuntime{Client: c, Scheme: scheme, OperatorNamespace: "openbao-operator-system"},
			})

			for _, enabled := range []bool{true, false} {
				cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: enabled}
				cluster.Generation++
				require.NoError(t, c.Update(t.Context(), cluster))
				_, err := r.Reconcile(t.Context(), logr.Discard(), cluster)
				require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
				reason, _ := operatorerrors.Reason(err)
				require.Equal(t, constants.ReasonPrerequisitesMissing, reason)

				storedSet, storedPod := &appsv1.StatefulSet{}, &corev1.Pod{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(set), storedSet))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(pod), storedPod))
				require.Equal(t, set.Spec, storedSet.Spec)
				for _, annotations := range []map[string]string{storedSet.Annotations, storedPod.Annotations} {
					_, granted := annotations[constants.AnnotationMaintenance]
					require.Equal(t, enabled, granted)
				}
				err = c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: generated}, &corev1.Secret{})
				require.True(t, apierrors.IsNotFound(err), "a replacement key was created")
			}
		})
	}
}

// Green publication returns its error through AdminOps, not infrastructure.
func TestGreenPrerequisiteErrorsHaveReason(t *testing.T) {
	for _, cause := range []error{portopenbao.ErrStaticUnsealSourceUnverified, workloadsvc.ErrStatefulSetPrerequisitesMissing} {
		status := controllerErrorStatus(fmt.Errorf("failed to create Green StatefulSet: %w", fmt.Errorf("%w: details", cause)))
		require.Equal(t, constants.ReasonPrerequisitesMissing, status.Reason)
		require.Contains(t, status.Message, "failed to create Green StatefulSet")
		require.Contains(t, status.Message, "details")
	}
	require.Equal(t, "Error", controllerErrorStatus(errors.New("other")).Reason)
}
