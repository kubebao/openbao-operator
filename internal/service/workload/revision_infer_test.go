package workload

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func newRevisionInferenceStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster, rev, image string, replicas int32) *appsv1.StatefulSet {
	name := resourceidentity.VoterStatefulSetName(cluster, rev)
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       cluster.Namespace,
			UID:             types.UID(name + "-uid"),
			Labels:          resourceidentity.Labels(cluster),
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(replicas),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, rev)},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: image}}},
			},
		},
	}
}

func newRevisionInferencePod(set *appsv1.StatefulSet, ordinal int32, ready bool) *corev1.Pod {
	condition := corev1.ConditionFalse
	if ready {
		condition = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            fmt.Sprintf("%s-%d", set.Name, ordinal),
			Namespace:       set.Namespace,
			Labels:          set.Spec.Template.ObjectMeta.DeepCopy().Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec: *set.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: condition}},
		},
	}
}

func revisionInferenceTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestRevisionPodHonorsStatefulSetStartingOrdinal(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	set := newRevisionInferenceStatefulSet(cluster, "blue", "openbao:test", 2)
	set.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 5}
	for _, ordinal := range []int32{4, 5, 6, 7} {
		pod := newRevisionInferencePod(set, ordinal, true)
		require.Equal(t, ordinal == 5 || ordinal == 6, resourceownership.IsStatefulSetPod(pod, set), pod.Name)
	}
}
