package resourceapply

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestNextVoterOnMissingPod(t *testing.T) {
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "test", UID: "set", Generation: 1},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), UpdateStrategy: portworkload.PartitionedStrategy(&appsv1.StatefulSet{}, 1)},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdateRevision: "revision"},
	}
	reader := fake.NewClientBuilder().WithObjects(sts).Build()
	for _, tc := range []struct {
		name       string
		activation portworkload.VoterActivation
		want       portworkload.VoterAction
	}{
		{"workload", portworkload.VoterActivation{}, portworkload.WaitForVoter},
		{"upgrade", portworkload.VoterActivation{UpgradePartition: ptr.To(int32(1))}, portworkload.WaitForVoter},
		{"retry verifies the replacement separately", portworkload.VoterActivation{RetryUID: func(string) types.UID { return "old" }}, portworkload.VerifyVoters},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step, err := NextVoter(t.Context(), reader, sts, tc.activation)
			require.NoError(t, err)
			require.Equal(t, tc.want, step.Action)
			require.Nil(t, step.Pod)
		})
	}
}

func TestDeleteVoterFences(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*appsv1.StatefulSet, *corev1.Pod)
		submitted bool
	}{
		{name: "publication changed", change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.ResourceVersion = "3" }},
		{name: "replacement set", change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.UID = "another" }},
		{name: "missing pod UID", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.UID = "" }},
		{name: "unrelated controller", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.OwnerReferences[0].UID = "other" }},
		{name: "response lost after delete", submitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "test", UID: "set", ResourceVersion: "1"}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "example-2", Namespace: sts.Namespace, UID: "old", ResourceVersion: "2", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}}
			observed := sts.DeepCopy()
			if tc.change != nil {
				tc.change(sts, pod)
			}
			submitted := false
			c := fake.NewClientBuilder().WithObjects(sts, pod).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					submitted = true
					optsApplied := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.Equal(t, &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}, optsApplied.Preconditions)
					require.NoError(t, c.Delete(ctx, obj, opts...))
					return context.DeadlineExceeded
				},
			}).Build()
			err := DeleteVoter(ctx, c, c, observed, pod)
			require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
			require.Equal(t, tc.submitted, submitted)
			err = c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
			if submitted {
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}
