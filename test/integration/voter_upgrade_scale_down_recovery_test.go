//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
)

func TestInterruptedFrozenVoterScaleDown(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminating=%t", terminating), func(t *testing.T) {
			testInterruptedFrozenVoterScaleDown(t, terminating)
		})
	}
}

func testInterruptedFrozenVoterScaleDown(t *testing.T, terminating bool) {
	t.Helper()
	f := newVoterScaleDownFixture(t, 5)
	cluster, operator, raft := f.cluster, f.operator, f.raft
	deps := f.deps
	key := client.ObjectKeyFromObject(cluster)
	reconcile := func() *appsv1.StatefulSet { return f.reconcile(t) }
	cluster.Spec.Replicas = 3
	cluster.Spec.Version = scaleDownTargetVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, cluster))
	frozen := reconcile()
	require.EqualValues(t, 4, *frozen.Spec.Replicas)
	require.Equal(t, [][2]int32{{5, 4}}, raft.steps)
	require.GreaterOrEqual(t, *frozen.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	raft.voters = 4
	reportVoterRollout(t, f.original, frozen, 4, scaleDownInitialVersion)

	// Fail only the apply after Raft removed voter 3. Preserve any partition
	// change made by the operator before that request.
	const failure = "injected post-removal failure"
	blocked := deps
	blocked.Kubernetes.Client = interceptor.NewClient(operator, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption,
		) error {
			if object, ok := obj.(client.Object); ok && object.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
				require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
				raft.voters = 3
				return apierrors.NewServiceUnavailable(failure)
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	_, err := app.NewInfraReconciler(blocked).Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorContains(t, err, failure)
	interrupted := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, interrupted))
	require.EqualValues(t, 4, *interrupted.Spec.Replicas)
	require.GreaterOrEqual(t, *interrupted.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
	markDepartingVoterUnavailable(t, operator, interrupted, terminating)

	resumed := reconcile()
	require.Equal(t, [][2]int32{{5, 4}, {4, 3}}, raft.steps)
	expected := interrupted.Spec.DeepCopy()
	*expected.Replicas = 3
	require.Equal(t, *expected, resumed.Spec)
	require.Equal(t, interrupted.Annotations, resumed.Annotations)
	require.Nil(t, cluster.Status.Upgrade)
}

func markDepartingVoterUnavailable(t *testing.T, operator client.Client, sts *appsv1.StatefulSet, terminating bool) {
	t.Helper()
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, *sts.Spec.Replicas-1)}
	victim := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, key, victim))
	victim.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, victim))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.ReadyReplicas--
	if terminating {
		before := victim.DeepCopy()
		victim.Finalizers = append(victim.Finalizers, "test.openbao.org/hold")
		require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(before)))
		t.Cleanup(func() {
			base := victim.DeepCopy()
			victim.Finalizers = before.Finalizers
			require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(base)))
		})
		require.NoError(t, operator.Delete(ctx, victim, client.Preconditions{UID: &victim.UID}))
		require.NoError(t, k8sClient.Get(ctx, key, victim))
		require.NotNil(t, victim.DeletionTimestamp)
		sts.Status.CurrentReplicas--
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}
