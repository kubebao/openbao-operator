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
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestRegisterBlueGreenBootstrap(t *testing.T) {
	const version = "2.7.3"
	image := constants.GetOpenBaoImage(version)
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name       string
		accepted   api.UpdateStrategyType
		prepare    func(*appsv1.StatefulSet, *corev1.Pod) client.Object
		registered bool
	}{
		{"before first strategy write", "", nil, true},
		{"after strategy write", api.UpdateStrategyBlueGreen, nil, true},
		{"already rolling", api.UpdateStrategyRollingUpdate, nil, false},
		{"missing owner marker", "", func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
			return nil
		}, false},
		{"foreign pod", "", func(s *appsv1.StatefulSet, p *corev1.Pod) client.Object {
			s.Status.ReadyReplicas = 0
			p.OwnerReferences[0].UID = "older-set"
			return nil
		}, false},
		{"ambiguous revision", api.UpdateStrategyBlueGreen, func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			other := s.DeepCopy()
			other.Name = "bao-previous-pool"
			other.UID = "old"
			other.Spec.Template.Labels[constants.LabelOpenBaoRevision] = "previous-pool"
			return other
		}, false},
		{"ignore reader", "", func(s *appsv1.StatefulSet, _ *corev1.Pod) client.Object {
			read := s.DeepCopy()
			read.Name = "bao-read"
			read.UID = "reader"
			return read
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 2}}
			c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
			c.Spec.Version = "2.7.8" // A later edit must not select a different revision.
			c.Spec.Replicas = 3
			c.Status.Initialized = true
			c.Status.AcceptedUpgradeStrategy = tc.accepted
			set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Name: "bao-original", Namespace: c.Namespace, UID: "set", Labels: resourceidentity.Labels(c),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
				Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID), constants.AnnotationVoterTemplateVersion: version, constants.AnnotationResolvedMainImage: image},
			}}
			set.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: "original"}
			set.Spec.Replicas = ptr.To(int32(1))
			set.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
			set.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
			set.Status = appsv1.StatefulSetStatus{CurrentRevision: "r1", UpdateRevision: "r1", Replicas: 1, ReadyReplicas: 1}
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: set.Name + "-0", UID: "pod", Namespace: c.Namespace,
				Labels:          map[string]string{portopenbao.LabelVersion: version},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			}}
			objs := []client.Object{c, set, p}
			if tc.prepare != nil {
				if extra := tc.prepare(set, p); extra != nil {
					objs = append(objs, extra)
				}
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(c).Build()
			apps := NewApplications(ApplicationsConfig{Client: k, APIReader: k})
			registered, err := apps.RegisterVersion(t.Context(), c)
			if tc.name == "ambiguous revision" {
				require.ErrorContains(t, err, "multiple voter StatefulSets")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.registered, registered)
			var after api.OpenBaoCluster
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), &after))
			if !tc.registered {
				require.Empty(t, after.Status.CurrentVersion)
				require.Nil(t, after.Status.BlueGreen)
				return
			}
			require.Equal(t, version, after.Status.CurrentVersion)
			require.Equal(t, api.UpdateStrategyBlueGreen, portworkload.EffectiveStrategy(&after))
			require.Equal(t, set.Name, portworkload.StableVoterStatefulSetName(&after))
			require.Equal(t, image, after.Status.BlueGreen.BlueImage)
			require.False(t, awaitingVersion(&after))
		})
	}
}
