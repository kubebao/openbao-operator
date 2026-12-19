//go:build integration

package integration

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestStaticKeyHoldPreservesReaderMaintenance(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "recover-voters")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) {
		status.Initialized = true
	})
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	controller := newControllerClient(t)
	// Only the reader still records the original generated key.
	labels := resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	reader := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ReadReplicaStatefulSetName(cluster), Namespace: namespace, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{integrationOwnerRef(cluster)},
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)), ServiceName: cluster.Name, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: constants.ContainerBao, Image: cluster.Spec.Image,
					VolumeMounts: []corev1.VolumeMount{{Name: "unseal", MountPath: "/etc/bao/unseal"}},
				}},
				Volumes: []corev1.Volume{{Name: "unseal", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: resourceidentity.UnsealSecretName(cluster)},
				}}},
			}},
		},
	}
	require.NoError(t, controller.Create(ctx, reader))
	reportScaleDownPods(t, reader, cluster.Spec.Version)
	const editor = "reader-maintainer"
	grantPodDeleteAccess(t, namespace, editor)
	grantClusterMaintenanceAccess(t, namespace, cluster.Name, editor)
	maintainer := newImpersonatedClient(t, editor)
	manager := workload.NewManager(controller, k8sScheme, "").WithReader(controller)
	for _, enabled := range []bool{true, false} {
		cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: enabled}
		require.NoError(t, k8sClient.Update(ctx, cluster))
		err := manager.EnsureStatefulSet(ctx, logr.Discard(), cluster, "fixture", newTestStatefulSetSpec(cluster))
		require.ErrorContains(t, err, "cannot verify the selected static unseal Secret")
		require.True(t, apierrors.IsNotFound(controller.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{})))
		stored := &appsv1.StatefulSet{}
		require.NoError(t, controller.Get(ctx, client.ObjectKeyFromObject(reader), stored))
		require.Equal(t, reader.Spec, stored.Spec)
		require.Equal(t, enabled, stored.Annotations[constants.AnnotationMaintenance] == testTrueString)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: reader.Name + "-0", Namespace: namespace}}
		require.NoError(t, controller.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		require.Equal(t, enabled, pod.Annotations[constants.AnnotationMaintenance] == testTrueString)
		err = maintainer.Delete(ctx, pod, client.DryRunAll)
		if enabled {
			require.NoError(t, err)
		} else {
			requireAdmissionDenied(t, err)
		}
	}
}

func TestVAP_OpenBaoCluster_StaticUnsealSourceIsImmutable(t *testing.T) {
	namespace := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, namespace)

	staticWith := func(secret string) *openbaov1alpha1.UnsealConfig {
		unseal := &openbaov1alpha1.UnsealConfig{Type: "static"}
		if secret != "" {
			unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: secret}
		}
		return unseal
	}
	tests := []struct {
		name      string
		initial   *openbaov1alpha1.UnsealConfig
		updated   *openbaov1alpha1.UnsealConfig
		wantError bool
	}{
		{name: "add reference to generated key", initial: nil, updated: staticWith("original-key"), wantError: true},
		{name: "change reference", initial: staticWith("original-key"), updated: staticWith("other-key"), wantError: true},
		{name: "remove reference", initial: staticWith("original-key"), updated: staticWith(""), wantError: true},
		{name: "keep reference", initial: staticWith("original-key"), updated: staticWith("original-key")},
		{name: "omit default static config", initial: nil, updated: staticWith("")},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalClusterObj(namespace, fmt.Sprintf("static-unseal-%d", index))
			cluster.Spec.Unseal = tt.initial
			require.NoError(t, k8sClient.Create(ctx, cluster))
			require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, cluster))

			cluster.Spec.Unseal = tt.updated
			err := k8sClient.Update(ctx, cluster, client.DryRunAll)
			if tt.wantError {
				requireAdmissionDenied(t, err)
				require.ErrorContains(t, err, "spec.unseal.credentialsSecretRef cannot be added, changed, or removed")
				return
			}
			require.NoError(t, err)
		})
	}
}
