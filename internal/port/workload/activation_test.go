package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func activationPool(replicas, partition int32) *appsv1.StatefulSet {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "bao-retained"},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
		Status:     appsv1.StatefulSetStatus{UpdateRevision: "new"},
	}
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}}
	return sts
}

func TestVoterTemplateSource(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "original", Generation: 3}}
	cluster.Status.CurrentVersion = "2.7.2"
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "retained"})
	sts := activationPool(3, 3)
	sts.Namespace, sts.UID, sts.Generation = cluster.Namespace, "serving", 7
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "bao:2.7.2"}}
	sts.Annotations = map[string]string{
		constants.AnnotationClusterGeneration: "2",
		constants.AnnotationOpenBaoOwnerUID:   string(cluster.UID),
		constants.AnnotationResolvedMainImage: "bao:2.7.2",
	}
	source, ok := VoterTemplateSource(cluster, sts)
	require.True(t, ok)
	require.Equal(t, int64(2), source)
	for _, tc := range []struct {
		name, key, value string
	}{
		{"foreign owner", constants.AnnotationOpenBaoOwnerUID, "other"},
		{"missing generation", constants.AnnotationClusterGeneration, ""},
		{"future request", constants.AnnotationClusterGeneration, "4"},
		{"different image", constants.AnnotationResolvedMainImage, "bao:2.7.3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := sts.DeepCopy()
			changed.Annotations[tc.key] = tc.value
			_, ok := VoterTemplateSource(cluster, changed)
			require.False(t, ok)
		})
	}
}

func TestCurrentReplicasReady(t *testing.T) {
	sts := activationPool(3, 3)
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
