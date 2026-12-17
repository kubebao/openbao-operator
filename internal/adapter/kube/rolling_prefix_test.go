package kube

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestObservePrefixRollout(t *testing.T) {
	cluster := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "tenant", UID: "cluster", Generation: 4},
		Spec:       api.OpenBaoClusterSpec{Version: "2.7.2", Replicas: 1},
		Status:     api.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "v2.7.2", BlueGreen: &api.BlueGreenStatus{BlueRevision: "blue"}},
	}

	image := "example.org/bao@sha256:" + strings.Repeat("a", 64)
	const name = "bao-blue"
	template := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: cluster.Namespace, UID: "voters",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationClusterGeneration: "4", constants.AnnotationResolvedMainImage: image},
		},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
	}
	template.Spec.Template.Spec.Containers = []corev1.Container{{Name: "sidecar", Image: "other:latest"}, {Name: constants.ContainerBao, Image: image}}
	voter := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name + "-0", Namespace: cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(template, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec: *template.Spec.Template.Spec.DeepCopy(),
	}
	for _, tc := range []struct {
		name    string
		change  func(*appsv1.StatefulSet, *corev1.Pod)
		want    portworkload.PrefixRollout
		wantErr bool
	}{
		{"same resolved digest", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Spec.Containers[0].Image = "other:older" }, portworkload.PrefixUnchanged, false},
		{"different resolved digest", func(_ *appsv1.StatefulSet, p *corev1.Pod) {
			p.Spec.Containers[1].Image = "example.org/bao@sha256:" + strings.Repeat("b", 64)
		}, portworkload.PrefixUpgrade, false},
		{"generation not yet published", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Annotations[constants.AnnotationClusterGeneration] = "3" }, portworkload.PrefixWaiting, false},
		{"set replaced", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.OwnerReferences[0].UID = "other" }, portworkload.PrefixWaiting, true},
		{"pod from old set", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences[0].UID = "old" }, portworkload.PrefixWaiting, false},
		{"missing voter", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Name = "unrelated" }, portworkload.PrefixWaiting, false},
		{"missing server container", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Spec.Containers = p.Spec.Containers[:1] }, portworkload.PrefixWaiting, false},
		{"terminating voter", func(_ *appsv1.StatefulSet, p *corev1.Pod) {
			p.Finalizers = []string{"example.org/hold"}
			p.DeletionTimestamp = ptr.To(metav1.Now())
		}, portworkload.PrefixWaiting, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sts, pod := template.DeepCopy(), voter.DeepCopy()
			tc.change(sts, pod)
			reader := fake.NewClientBuilder().WithObjects(sts, pod).Build()
			got, err := ObservePrefixRollout(t.Context(), reader, cluster)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantErr, err != nil)
		})
	}
	t.Run("temporary read failure", func(t *testing.T) {
		failure := errors.New("read unavailable")
		for _, failPod := range []bool{false, true} {
			reader := fake.NewClientBuilder().WithObjects(template).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Pod); ok == failPod {
						return failure
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			got, err := ObservePrefixRollout(t.Context(), reader, cluster)
			require.ErrorIs(t, err, failure)
			require.Equal(t, portworkload.PrefixWaiting, got)
		}
	})
}
