package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A full partition recreates voters from the original revision. Its inputs,
// not those of the published template, decide whether a voter can restart.
func TestVoterRestartSource(t *testing.T) {
	const original, published = "original", "published"
	volumes := func(name string) []corev1.Volume { return []corev1.Volume{{Name: name}} }
	for _, tc := range []struct {
		name string
		set  func(*appsv1.StatefulSet)
		pod  func(*corev1.Pod)
		want string
	}{
		{name: "frozen rollout", want: original},
		{name: "matching revisions", want: published, set: func(s *appsv1.StatefulSet) { s.Status.CurrentRevision = published }},
		{name: "OnDelete", want: published, set: func(s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		}},
		{name: "partial partition", set: func(s *appsv1.StatefulSet) { *s.Spec.UpdateStrategy.RollingUpdate.Partition = 2 }},
		{name: "updated voter", set: func(s *appsv1.StatefulSet) { s.Status.UpdatedReplicas = 1 }},
		{name: "unready voter", want: original, pod: func(p *corev1.Pod) { p.Status.Conditions = nil }},
		{name: "foreign voter", pod: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "earlier-voters" }},
		{name: "voter on another revision", pod: func(p *corev1.Pod) { p.Labels[appsv1.StatefulSetRevisionLabel] = published }},
		{name: "missing voter", pod: func(p *corev1.Pod) { p.Name = "voters-1" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalCluster("voters", "test")
			set := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "voters", Namespace: "test", UID: "voters-uid"},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To[int32](3),
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
						Type:          appsv1.RollingUpdateStatefulSetStrategyType,
						RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](3)},
					},
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: volumes(published)}},
				},
				Status: appsv1.StatefulSetStatus{Replicas: 3, CurrentRevision: original, UpdateRevision: published},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "voters-0", Namespace: "test", UID: "pod-uid",
					Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: original},
					Annotations:     map[string]string{configHashAnnotation: original},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				},
				Spec:   corev1.PodSpec{Volumes: volumes(original)},
				Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
			}
			if tc.set != nil {
				tc.set(set)
			}
			if tc.pod != nil {
				tc.pod(pod)
			}
			before := set.DeepCopy()
			source, ready, err := workloadOwnershipManager(cluster, []client.Object{pod}...).voterRestartSource(t.Context(), set)
			require.Equal(t, before, set)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want == published || len(pod.Status.Conditions) > 0, ready)
			require.Equal(t, tc.want, source.Spec.Template.Spec.Volumes[0].Name)
			if tc.want == original {
				require.Equal(t, original, source.Spec.Template.Annotations[configHashAnnotation])
			}
		})
	}
}
