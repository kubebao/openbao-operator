package workload

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestReadVoterRestartConfig(t *testing.T) {
	const content = "disable_mlock = true"
	cluster := newMinimalCluster("bao", "ns")
	for _, tt := range []struct {
		name   string
		change func(*corev1.ConfigMap)
		valid  bool
	}{
		{"legacy ownership", func(_ *corev1.ConfigMap) {}, true},
		{"current ownership", func(cm *corev1.ConfigMap) {
			cm.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
		}, true},
		{"conflicting UID", func(cm *corev1.ConfigMap) {
			cm.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: otherVoterOwner}
		}, false},
		{"not controlled", func(cm *corev1.ConfigMap) { cm.OwnerReferences = nil }, false},
		{"missing file", func(cm *corev1.ConfigMap) { cm.Data = nil }, false},
		{"different bytes", func(cm *corev1.ConfigMap) { cm.Data[configFileName] = "unpublished" }, false},
		{"terminating", func(cm *corev1.ConfigMap) {
			cm.Finalizers = []string{"test.openbao.org/hold"}
			cm.DeletionTimestamp = ptr.To(metav1.Now())
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sts, err := buildStatefulSetWithRevision(cluster, content, true, "", "", "promoted", "")
			require.NoError(t, err)
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = rolloutNewRevision, rolloutNewRevision
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapNameWithRevision(cluster, "promoted"),
				Labels:          resourceidentity.Labels(cluster),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
			}, Data: map[string]string{configFileName: content}}
			tt.change(cm)
			reader := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cm).Build()
			m := NewManager(newTestClient(t), testScheme, "").WithReader(reader)
			spec, got, err := m.ReadVoterRestartConfig(t.Context(), cluster, sts)
			if tt.valid {
				require.NoError(t, err)
				require.Equal(t, content, got)
				require.Equal(t, &sts.Spec.Template.Spec, spec)
				return
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "unpublished")
			require.Empty(t, got)
			require.Nil(t, spec)
		})
	}
}

func TestVoterRestartUsesReplacementRevision(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
		want   string
	}{
		{"partition", func(_ *appsv1.StatefulSet, _ *corev1.Pod) {}, "original"},
		{"OnDelete", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		}, "pending"},
		{"wrong owner", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences[0].UID = otherVoterOwner }, ""},
		{"wrong revision", func(_ *appsv1.StatefulSet, p *corev1.Pod) {
			p.Labels[appsv1.StatefulSetRevisionLabel] = "foreign-revision"
		}, ""},
		{"unready", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Status.Conditions = nil }, ""},
		{"rollout starting", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(2))
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, sts, _ := voterTemplateFixture(t)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
			sts.Spec.Template.Annotations = map[string]string{configHashAnnotation: "pending"}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: sts.Namespace, Name: sts.Name + "-0", UID: "retained",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: sts.Status.CurrentRevision},
				Annotations:     map[string]string{configHashAnnotation: "original"},
			}, Spec: corev1.PodSpec{ServiceAccountName: "original"}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			sts.Spec.Template.Spec.ServiceAccountName = "pending"
			tt.change(sts, pod)
			reader := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
			m := NewManager(newTestClient(t), testScheme, "").WithReader(reader)
			spec, hash, err := m.voterRestartTemplate(t.Context(), sts)
			if tt.want == "" {
				require.Error(t, err)
				require.Nil(t, spec)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, hash)
			require.Equal(t, tt.want, spec.ServiceAccountName)
		})
	}
}
