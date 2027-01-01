//go:build integration
// +build integration

package integration

import (
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestVoterReplacementOptimisticLockConflict(t *testing.T) {
	namespace := newTestNamespace(t)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rolling-conflict", Namespace: namespace},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: "rolling-conflict",
			Replicas:    ptr.To(int32(1)),
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rolling-conflict"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "rolling-conflict"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "bao", Image: "openbao/openbao:2.6.2",
				}}},
			},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, sts))

	stale := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), stale))
	current := stale.DeepCopy()
	current.Annotations = map[string]string{"example.com/other-writer": "true"}
	require.NoError(t, k8sClient.Update(ctx, current))

	write := func(before *appsv1.StatefulSet) error {
		after := before.DeepCopy()
		metav1.SetMetaDataAnnotation(&after.ObjectMeta, constants.AnnotationVoterReplacement, "expected-uid")
		return resourceapply.PatchVoterRollout(ctx, k8sClient, before, after)
	}
	require.True(t, apierrors.IsConflict(write(stale)))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), current))
	require.Empty(t, current.Annotations[constants.AnnotationVoterReplacement])
	require.NoError(t, write(current))
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), current))
	require.Equal(t, "expected-uid", current.Annotations[constants.AnnotationVoterReplacement])
	require.Equal(t, "true", current.Annotations["example.com/other-writer"])
}
