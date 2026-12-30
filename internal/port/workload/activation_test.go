package workload

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func activationPool(replicas, partition int32) (*appsv1.StatefulSet, map[string]*corev1.Pod) {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "bao-retained"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{UpdateRevision: "new"},
	}
	sts.Spec.UpdateStrategy = PartitionedStrategy(sts, partition)
	pods := make(map[string]*corev1.Pod, replicas)
	for ordinal := range replicas {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		revision := "old"
		if ordinal >= partition {
			revision = sts.Status.UpdateRevision
		}
		pods[name] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{appsv1.StatefulSetRevisionLabel: revision}},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	return sts, pods
}

func TestRetainedVoterTemplateSource(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "original", Generation: 3}}
	cluster.Status.CurrentVersion = "2.7.2"
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "retained"})
	sts, _ := activationPool(3, 3)
	sts.Namespace, sts.UID, sts.Generation = cluster.Namespace, "serving", 7
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "bao:2.7.2"}}
	sts.Annotations = map[string]string{
		constants.AnnotationClusterGeneration:    "2",
		constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
		constants.AnnotationResolvedMainImage:    "bao:2.7.2",
		constants.AnnotationVoterTemplateVersion: cluster.Status.CurrentVersion,
		constants.AnnotationVoterRolloutTemplate: DeferredVoterTemplatePrefix + strings.Repeat("a", 64),
	}
	source, ok := VoterTemplateSource(cluster, sts)
	require.True(t, ok)
	require.Equal(t, int64(2), source)
	require.True(t, DeferredVoterPromotion(cluster, sts))
	require.False(t, SettledVoterPromotion(cluster, sts), "valid provenance does not imply observation")
	for _, tc := range []struct {
		name, key, value string
	}{
		{"foreign owner", constants.AnnotationOpenBaoOwnerUID, "other"},
		{"missing generation", constants.AnnotationClusterGeneration, ""},
		{"future request", constants.AnnotationClusterGeneration, "4"},
		{"different image", constants.AnnotationResolvedMainImage, "bao:2.7.3"},
		{"short revision", constants.AnnotationVoterRolloutTemplate, DeferredVoterTemplatePrefix + strings.Repeat("a", 16)},
		{"invalid fingerprint", constants.AnnotationVoterRolloutTemplate, DeferredVoterTemplatePrefix + strings.Repeat("z", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sts.DeepCopy()
			changed.Annotations[tc.key] = tc.value
			require.False(t, DeferredVoterPromotion(cluster, changed))
		})
	}
}

func TestCurrentReplicasReady(t *testing.T) {
	sts, _ := activationPool(3, 3)
	sts.Generation, sts.Status.ObservedGeneration = 5, 5
	sts.Status.CurrentRevision = "current"
	sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
	require.True(t, CurrentReplicasReady(sts), "a new template can wait behind a partition")
	require.False(t, CurrentReplicasReady(nil))
	for _, tc := range []struct {
		name   string
		change func(s *appsv1.StatefulSet)
	}{
		{"missing count", func(s *appsv1.StatefulSet) { s.Spec.Replicas = nil }},
		{"unobserved generation", func(s *appsv1.StatefulSet) { s.Generation++ }},
		{"previous count", func(s *appsv1.StatefulSet) { s.Status.Replicas++ }},
		{"mixed revisions", func(s *appsv1.StatefulSet) { s.Status.CurrentReplicas-- }},
		{"unavailable", func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas-- }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := sts.DeepCopy()
			tc.change(other)
			require.False(t, CurrentReplicasReady(other))
		})
	}
}

func TestVoterActivationUsesPublishedOrder(t *testing.T) {
	for _, replicas := range []int32{3, 5} {
		for partition := replicas; partition >= 0; partition-- {
			sts, pods := activationPool(replicas, partition)
			read := func(name string) (*corev1.Pod, error) { return pods[name], nil }
			for _, activation := range []VoterActivation{{}, {UpgradePartition: &partition}} {
				step, err := activation.Next(sts, read)
				require.NoError(t, err)
				if partition == 0 {
					require.Equal(t, VerifyVoters, step.Action)
					require.Nil(t, step.Pod)
					continue
				}
				require.Equal(t, ReleaseVoterPartition, step.Action)
				require.True(t, step.NeedsRelease)
				require.Equal(t, partition-1, step.Ordinal)
				require.Same(t, pods[fmt.Sprintf("%s-%d", sts.Name, partition-1)], step.Pod)
			}
			if partition < replicas {
				// The recorded checkpoint still precedes this release.
				upgrade := VoterActivation{UpgradePartition: ptr.To(partition + 1)}
				step, err := upgrade.Next(sts, read)
				require.NoError(t, err)
				require.Equal(t, ConfirmVoter, step.Action)
				require.False(t, step.NeedsRelease)
				require.Equal(t, partition, step.Ordinal)
			}
		}
	}
}

func TestVoterActivationRepairAuthority(t *testing.T) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "bao"}, Spec: appsv1.StatefulSetSpec{
		Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "published"}}}},
	}, Status: appsv1.StatefulSetStatus{UpdateRevision: "new"}}
	sts.Spec.UpdateStrategy = PartitionedStrategy(sts, 0)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-0", UID: "original",
		Labels: map[string]string{appsv1.StatefulSetRevisionLabel: "old"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "stale"}}}}
	read := func(string) (*corev1.Pod, error) { return pod, nil }
	upgrade := VoterActivation{UpgradePartition: ptr.To(int32(1))}
	retry := VoterActivation{RetryUID: func(string) types.UID { return "original" }}

	step, err := (VoterActivation{}).Next(sts, read)
	require.NoError(t, err)
	require.Equal(t, WaitForVoter, step.Action, "ordinary rollout cannot delete a released Pod")
	for _, activation := range []VoterActivation{upgrade, retry} {
		step, err = activation.Next(sts, read)
		require.NoError(t, err)
		require.Equal(t, RepairVoter, step.Action)
		require.Same(t, pod, step.Pod)
	}
	pod.UID = "replacement"
	step, err = retry.Next(sts, read)
	require.NoError(t, err)
	require.Equal(t, VerifyVoters, step.Action)
	require.Nil(t, step.Pod, "retry cannot select a replacement with the same name")
}
