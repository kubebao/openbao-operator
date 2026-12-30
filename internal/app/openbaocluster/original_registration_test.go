package openbaocluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func registrationPool(c *api.OpenBaoCluster, revision, version string) (*appsv1.StatefulSet, *corev1.Pod) {
	image := constants.GetOpenBaoImage(version)
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.VoterStatefulSetName(c, revision), Namespace: c.Namespace, UID: "set", Labels: resourceidentity.Labels(c),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID), constants.AnnotationVoterTemplateVersion: version, constants.AnnotationResolvedMainImage: image},
	}}
	set.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: revision}
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	set.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	set.Status = appsv1.StatefulSetStatus{CurrentRevision: "r1", UpdateRevision: "r1", Replicas: 1, ReadyReplicas: 1}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "pod", Namespace: c.Namespace,
		Labels:          resourceidentity.VoterPodSelectorLabelsWithRevision(c, revision),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}

	p.Labels[portopenbao.LabelVersion] = version
	return set, p
}

func TestRegisterOriginalBeforeOwnerMigration(t *testing.T) {
	const version = "2.7.3"
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
	}{
		{name: "original rolling installation"},
		{"unidentified workload", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Labels = nil }},
		{"conflicting owner", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "prior-cluster-uid"
		}},
		{"empty provenance", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Annotations[constants.AnnotationOpenBaoOwnerUID] = "" }},
		{"wrong controller", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.OwnerReferences[0].Name = "different-cluster" }},
		{"replaced Pod", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences[0].UID = "retired-set" }},
		{"on delete", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 2}}
			c.Status.Initialized = true
			c.Spec.Version = "2.7.8" // The requested upgrade cannot establish the installed version.
			s, p := registrationPool(c, "", version)
			s.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
			if tc.change != nil {
				tc.change(s, p)
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, s, p).WithStatusSubresource(c).Build()
			registered, err := NewApplications(ApplicationsConfig{Client: k, APIReader: k}).RegisterVersion(t.Context(), c)
			var after api.OpenBaoCluster
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), &after))
			if tc.change != nil {
				if s.Labels == nil {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				require.False(t, registered)
				require.Empty(t, after.Status.CurrentVersion)
				require.Nil(t, after.Status.ServingVoters())
				return
			}
			require.NoError(t, err)
			require.True(t, registered)
			require.Equal(t, version, after.Status.CurrentVersion)
			require.Equal(t, &api.VoterPoolIdentity{}, after.Status.ServingVoters())
			require.Nil(t, after.Status.BlueGreen)
			var unchanged appsv1.StatefulSet
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(s), &unchanged))
			require.NotContains(t, unchanged.Annotations, constants.AnnotationOpenBaoOwnerUID)
		})
	}
}
