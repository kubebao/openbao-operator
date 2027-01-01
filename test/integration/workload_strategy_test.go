//go:build integration

package integration

import (
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/workload"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestLegacyPartitionBlocksMigration(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	sts := f.original.DeepCopy()
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))}}
	require.NoError(t, f.operator.Update(ctx, sts))
	f.cluster.Spec.Version = scaleDownTargetVersion
	f.cluster.Spec.Image = "openbao/openbao:" + f.cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	for range 2 {
		require.ErrorContains(t, reconcilePreparedPools(f.deps, f.cluster), "previous controller")
		got := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), got))
		require.Equal(t, sts.Spec, got.Spec)
		require.Nil(t, f.cluster.Status.Upgrade)
	}
}

func completeOrdinaryRollout(t *testing.T, operator client.Client, c *api.OpenBaoCluster) {
	t.Helper()
	raft := &rolloutScaleDownRaft{voters: int(c.Spec.Replicas), index: 10}
	for range 2 {
		mgr := workload.NewManager(operator, k8sScheme, "").WithRaftMembershipReader(raft)
		_, err := mgr.ReconcileVoterRollout(ctx, logr.Discard(), c)
		require.NoError(t, err)
		raft.index++
	}
	sts := &appsv1.StatefulSet{}
	require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(c), sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutPending])
}
