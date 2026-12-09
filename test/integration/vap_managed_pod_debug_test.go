//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestVAP_ManagedPodDebugRequiresMaintenance(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	const clusterName = "example"
	const managedName = "managed-pod"
	const unmanagedName = "unmanaged-pod"
	const debugger = "pod-debugger"
	const debugSubresource = "ephemeralcontainers"
	const deniedMessage = "Direct modification of OpenBao-managed resources is prohibited"

	controller := newPrivilegedImpersonatedClient(t, controllerUsername)
	createManagedMaintenancePod(t, controller, namespace, clusterName, managedName)

	unmanaged := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: unmanagedName, Namespace: namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.9"}},
		},
	}
	require.NoError(t, k8sClient.Create(t.Context(), unmanaged))
	grantNamespacedResourceVerbs(t, namespace, debugger, "pod-debug", "", "pods/"+debugSubresource,
		[]string{managedName, unmanagedName}, "update")

	debugClient := newImpersonatedClient(t, debugger)
	addDebugContainer := func(name string) error {
		pod := &corev1.Pod{}
		if err := k8sClient.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, pod); err != nil {
			return err
		}
		pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name:  "debug",
				Image: "registry.k8s.io/pause:3.9",
			},
		}}
		return debugClient.SubResource(debugSubresource).Update(t.Context(), pod, client.DryRunAll)
	}

	// All requests are dry runs. No debug containers are persisted or started.
	require.NoError(t, addDebugContainer(unmanagedName))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err := addDebugContainer(managedName)
		assert.ErrorContains(c, err, deniedMessage)
	}, 5*time.Second, 100*time.Millisecond)

	grantClusterMaintenanceAccess(t, namespace, clusterName, debugger)
	waitForResourceAuthorization(t, debugger, namespace, "kubebao.org", "openbaoclusters", clusterName, "maintenance")
	require.NoError(t, addDebugContainer(managedName))

	// A maintenance grant does not authorize direct mutations outside maintenance mode.
	managed := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: managedName}, managed))
	before := managed.DeepCopy()
	delete(managed.Annotations, constants.AnnotationMaintenance)
	require.NoError(t, controller.Patch(t.Context(), managed, client.MergeFrom(before)))
	require.ErrorContains(t, addDebugContainer(managedName), deniedMessage)
}
