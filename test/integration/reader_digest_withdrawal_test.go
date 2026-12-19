//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestWithdrawPrefixWithUnavailableOriginalReader(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	const version = "2.7.3-rc.1"
	original := "example.org/bao@sha256:" + strings.Repeat("a", 64)
	target := "example.org/bao@sha256:" + strings.Repeat("b", 64)
	f := newVoterScaleDownFixtureWithSetup(t, 1, func(c *api.OpenBaoCluster) {
		c.Spec.Image, c.Spec.Version = original, version
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	})
	f.raft.readers = 2
	f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
	f.reportSettledPool(t, f.original)
	reads := f.reportReadyReadPool(t)
	key := client.ObjectKeyFromObject(reads)
	c := f.cluster
	c.Spec.Image, c.Spec.Version = target, "v"+version
	require.NoError(t, k8sClient.Update(ctx, c))
	held := f.reconcile(t)
	require.True(t, portworkload.HasVoterPrefixHold(held))
	held.Status.UpdateRevision = "pending"
	held.Status.UpdatedReplicas = 0
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	require.NoError(t, k8sClient.Get(ctx, key, reads))
	require.Equal(t, target, reads.Annotations[constants.AnnotationResolvedMainImage])

	// The first reader still has its original registration but is unreachable.
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: key.Name + "-0"}, pod))
	require.Equal(t, original, portworkload.OpenBaoContainerImage(&pod.Spec))
	require.Equal(t, version, pod.Labels[portopenbao.LabelVersion])
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, pod))

	// The second reader cannot pull the target image.
	controller := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	pod = &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: key.Name + "-1"}, pod))
	require.NoError(t, controller.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	template := reads.Spec.Template.DeepCopy()
	template.Labels[appsv1.StatefulSetRevisionLabel] = "pending"
	failed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: pod.Name, Namespace: pod.Namespace, Labels: template.Labels, Annotations: template.Annotations,
			OwnerReferences: pod.OwnerReferences,
		},
		Spec: template.Spec,
	}
	failed.Spec.Volumes = append(failed.Spec.Volumes, corev1.Volume{
		Name: constants.VolumeData,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + pod.Name},
		},
	})
	require.NoError(t, controller.Create(ctx, failed))
	failed.Status.Phase = corev1.PodPending
	failed.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: constants.ContainerBao, Image: target,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, failed))
	reads.Status.ObservedGeneration = reads.Generation
	reads.Status.CurrentReplicas, reads.Status.UpdatedReplicas, reads.Status.ReadyReplicas = 1, 1, 0
	reads.Status.UpdateRevision = "pending"
	require.NoError(t, k8sClient.Status().Update(ctx, reads))

	c.Spec.Image, c.Spec.Version = original, version
	c.Spec.ReadReplicas.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, c))
	for range 2 {
		voters := f.reconcile(t)
		require.EqualValues(t, 1, *voters.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.Empty(t, f.raft.steps)
		require.NoError(t, k8sClient.Get(ctx, key, reads))
		require.Equal(t, original, portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec))
		require.Equal(t, original, reads.Annotations[constants.AnnotationResolvedMainImage])
		require.EqualValues(t, 2, *reads.Spec.Replicas)
	}
}
