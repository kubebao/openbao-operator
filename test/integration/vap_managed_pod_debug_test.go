//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestVAP_ManagedPodDebugRequiresMaintenance(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	const clusterName = "example"
	const managedName = "managed-pod"
	const unmanagedName = "unmanaged-pod"
	const readerName = "reader-pod"
	const backupName = "backup-pod"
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
	cluster := newMinimalClusterObj(namespace, clusterName)
	reader := unmanaged.DeepCopy()
	reader.Name = readerName
	reader.Labels = resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	reader.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "StatefulSet", Name: resourceidentity.ReadReplicaStatefulSetName(cluster),
		UID: "reader-uid", Controller: ptr.To(true),
	}}
	reader.Annotations = map[string]string{constants.AnnotationMaintenance: testTrueString}
	require.NoError(t, controller.Create(t.Context(), reader))

	// A backup Pod can match the voter selector and retain an old maintenance annotation.
	backup := unmanaged.DeepCopy()
	backup.Name = backupName
	backup.Labels = resourceidentity.VoterPodSelectorLabels(cluster)
	backup.Labels[constants.LabelOpenBaoComponent] = constants.ComponentBackup
	backup.Labels[constants.LabelOpenBaoBackupType] = constants.BackupTypeScheduled
	backup.OwnerReferences = []metav1.OwnerReference{
		{APIVersion: "batch/v1", Kind: "Job", Name: "backup", UID: "job-uid", Controller: ptr.To(true)},
		{APIVersion: "apps/v1", Kind: "StatefulSet", Name: clusterName, UID: "voter-uid"},
	}
	require.NoError(t, controller.Create(t.Context(), backup))
	require.NoError(t, k8sClient.Create(t.Context(), unmanaged))
	grantNamespacedResourceVerbs(t, namespace, debugger, "pod-debug", "", "pods/"+debugSubresource,
		[]string{managedName, unmanagedName, readerName, backupName}, "update")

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
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		err := addDebugContainer(managedName)
		assert.ErrorContains(c, err, deniedMessage)
	}, 5*time.Second, 100*time.Millisecond)
	require.NoError(t, addDebugContainer(unmanagedName))

	grantClusterMaintenanceAccess(t, namespace, clusterName, debugger)
	waitForResourceAuthorization(t, debugger, namespace, "kubebao.org", "openbaoclusters", clusterName, "maintenance")
	require.NoError(t, addDebugContainer(managedName))
	require.NoError(t, addDebugContainer(readerName))
	require.ErrorContains(t, addDebugContainer(backupName), deniedMessage)
	unmarked := backup.DeepCopy()
	backup.Annotations = map[string]string{constants.AnnotationMaintenance: testTrueString}
	require.NoError(t, controller.Patch(t.Context(), backup, client.MergeFrom(unmarked)))
	require.ErrorContains(t, addDebugContainer(backupName), deniedMessage)
	checkPodMaintenanceMutations(t, debugger, reader, backup)

	// A maintenance grant does not authorize direct mutations outside maintenance mode.
	managed := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: managedName}, managed))
	before := managed.DeepCopy()
	delete(managed.Annotations, constants.AnnotationMaintenance)
	require.NoError(t, controller.Patch(t.Context(), managed, client.MergeFrom(before)))
	require.ErrorContains(t, addDebugContainer(managedName), deniedMessage)

	// Revoking the grant also denies access while the reader is still annotated.
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace, Name: "cluster-maintenance-access-binding",
	}}
	require.NoError(t, k8sClient.Delete(t.Context(), binding))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.ErrorContains(c, addDebugContainer(readerName), deniedMessage)
	}, 5*time.Second, 100*time.Millisecond)
	require.NoError(t, addDebugContainer(unmanagedName))
}

// A maintenance annotation left by an older controller must not authorize
// ordinary updates or deletes on a Job Pod. The same grant covers the reader.
func checkPodMaintenanceMutations(t *testing.T, user string, reader, backup *corev1.Pod) {
	t.Helper()
	grantNamespacedResourceVerbs(t, reader.Namespace, user, "pod-maintenance", "", "pods",
		[]string{reader.Name, backup.Name}, "patch", "delete")
	for _, verb := range []string{"patch", "delete"} {
		waitForResourceAuthorization(t, user, reader.Namespace, "", "pods", reader.Name, verb)
	}

	editor := newImpersonatedClient(t, user)
	patch := func(pod *corev1.Pod) error {
		updated := pod.DeepCopy()
		updated.Annotations["example.org/inspection"] = "requested"
		return editor.Patch(t.Context(), updated, client.MergeFrom(pod), client.DryRunAll)
	}
	require.NoError(t, patch(reader))
	require.NoError(t, editor.Delete(t.Context(), reader, client.DryRunAll))
	const denied = "Direct modification of OpenBao-managed resources is prohibited"
	assert.ErrorContains(t, patch(backup), denied)
	assert.ErrorContains(t, editor.Delete(t.Context(), backup, client.DryRunAll), denied)
}
