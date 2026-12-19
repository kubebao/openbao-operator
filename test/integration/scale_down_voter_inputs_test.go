//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestScaleDownRechecksMountedVoterInputs(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, tt := range []struct {
		name              string
		onDelete, partial bool
	}{
		{name: "partition holds every voter"},
		{name: "OnDelete", onDelete: true},
		{name: "partial rollout", partial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			sts := f.original
			f.reportSettledPool(t, sts)
			before := sts.DeepCopy()
			partition := int32(3)
			if tt.partial {
				partition = 2
			}
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
			}
			if tt.onDelete {
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			}
			sts.Spec.Template.Annotations["test.openbao.org/pending"] = "true"
			require.NoError(t, f.operator.Patch(ctx, sts, client.MergeFrom(before)))
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.UpdateRevision = "pending"
			sts.Status.CurrentReplicas = partition
			sts.Status.UpdatedReplicas = 3 - partition
			require.NoError(t, k8sClient.Status().Update(ctx, sts))
			requestVoterReduction(t, f)

			// Lose the input after the initial authority check. The StatefulSet
			// still reports every voter Ready.
			key := client.ObjectKey{Namespace: sts.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
			cm := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, key, cm))
			loseInput := func() { require.NoError(t, f.operator.Delete(ctx, cm)) }
			if tt.partial {
				// A partial rollout must stop before membership preparation.
				loseInput()
			} else {
				f.raft.beforeChange = loseInput
			}
			got := f.reconcile(t)
			require.Empty(t, f.raft.steps)
			require.Equal(t, sts.Spec, got.Spec)
			f.raft.beforeChange = nil
			cm.UID, cm.ResourceVersion = "", ""
			require.NoError(t, f.operator.Create(ctx, cm))
			got = f.reconcile(t)
			if tt.partial {
				require.Empty(t, f.raft.steps)
				require.Equal(t, sts.Spec, got.Spec)
				return
			}
			require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
			sts.Spec.Replicas = ptr.To(int32(2))
			require.Equal(t, sts.Spec, got.Spec)
		})
	}
}

func TestScaleDownRechecksSettledVoterInputs(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name  string
		input func(*api.OpenBaoCluster) string
	}{
		{"server configuration", resourceidentity.ConfigMapName},
		{"self-init marker", resourceidentity.ConfigInitMapName},
		{"unseal key", resourceidentity.UnsealSecretName},
		{"TLS certificate", resourceidentity.TLSServerSecretName},
		{"readiness changed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			f.reportSettledPool(t, f.original)
			requestVoterReduction(t, f)
			// Change what the API reader sees between preparation and the
			// last check. The cached client continues to report a healthy pool.
			started, intercepted := false, false
			f.raft.beforeChange = func() { started = true }
			f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
				Get: func(c context.Context, next client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := next.Get(c, key, obj, opts...); err != nil || !started {
						return err
					}
					if tc.input != nil && key.Name == tc.input(f.cluster) {
						intercepted = true
						return errors.New("voter input read unavailable")
					}
					if s, ok := obj.(*appsv1.StatefulSet); ok && tc.input == nil {
						intercepted = true
						s.Status.ReadyReplicas--
					}
					return nil
				},
			})
			got := f.reconcile(t)
			require.True(t, intercepted)
			require.Empty(t, f.raft.steps)
			require.Equal(t, f.original.Spec, got.Spec)
			f.deps.Kubernetes.APIReader = f.operator
			got = f.reconcile(t)
			require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
			require.Equal(t, int32(2), *got.Spec.Replicas)
		})
	}
}

func requestVoterReduction(t *testing.T, f *voterScaleDownFixture) {
	t.Helper()
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.cluster), f.cluster))
	f.cluster.Spec.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
}

func TestScaleDownCompletesConfirmedRemovalDespiteInputLoss(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 2)
	f.reportSettledPool(t, f.original)
	requestVoterReduction(t, f)
	f.raft.afterPrepare = func() {
		cm := &corev1.ConfigMap{}
		cm.Namespace = f.cluster.Namespace
		cm.Name = resourceidentity.ConfigMapName(f.cluster)
		require.NoError(t, f.operator.Delete(ctx, cm))
	}
	got := f.reconcile(t)
	require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
	require.Equal(t, int32(1), *got.Spec.Replicas)
}
