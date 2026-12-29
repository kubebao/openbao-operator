package bluegreen

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func rollbackFixture(t *testing.T) (*api.OpenBaoCluster, client.Client) {
	t.Helper()
	cluster := newPhaseMachineCluster()
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	bg := cluster.Status.BlueGreen
	bg.Phase, bg.OperationID = api.PhaseRollbackCleanup, "bg-v2-discard"
	bg.GreenRevision = upgrade.RequestedGreenRevision(&cluster.Spec)
	core.CaptureBlueGreenTarget(cluster)
	cluster.Status.OperationLock = &api.OperationLockStatus{
		Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	sts := newManagedCleanupStatefulSet(cluster, bg.BlueRevision)
	sts.Spec.Replicas = &cluster.Spec.Replicas
	removed := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(bg))
	c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).
		WithStatusSubresource(cluster).WithObjects(cluster, sts, removed).Build()
	return cluster, c
}

// Each pass starts a new manager and reads only persisted status.
func reconcileDiscard(t *testing.T, c client.Client, cluster *api.OpenBaoCluster) *api.OpenBaoCluster {
	t.Helper()
	ctx := t.Context()
	key := client.ObjectKeyFromObject(cluster)
	current := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(ctx, key, current))
	mgr := &Manager{client: c, reader: c, scheme: c.Scheme(),
		clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	before := current.DeepCopy()
	result, err := mgr.Reconcile(ctx, logr.Discard(), current)
	require.NoError(t, err)
	writer := func(ctx context.Context, _ *api.OpenBaoCluster,
		apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
		live := &api.OpenBaoCluster{}
		require.NoError(t, c.Get(ctx, key, live))
		if err := apply(live); err != nil {
			return err
		}
		return c.Status().Update(ctx, live)
	}
	require.NoError(t, upgrade.CommitTransition(ctx, writer, before, current, result))
	saved := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(ctx, key, saved))
	return saved
}

func TestRolledBackTargetWaitsForRetry(t *testing.T) {
	t.Parallel()
	cluster, c := rollbackFixture(t)
	settled := reconcileDiscard(t, c, cluster)
	require.Equal(t, api.PhaseIdle, settled.Status.BlueGreen.Phase)
	require.Equal(t, api.UpgradeRolledBack, settled.Status.Operations.Upgrade.Last.Outcome)
	require.Nil(t, settled.Status.OperationLock)
	for range 2 {
		next := reconcileDiscard(t, c, cluster)
		require.Nil(t, next.Status.OperationLock, "An unchanged failed target must not take another upgrade lock")
		require.Equal(t, settled.Status, next.Status)
	}
}

func TestRolledBackTargetRequiresFreshToken(t *testing.T) {
	t.Parallel()
	cluster, c := rollbackFixture(t)
	ctx := t.Context()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "during-rollback"}
	require.NoError(t, c.Update(ctx, cluster))
	settled := reconcileDiscard(t, c, cluster)
	require.True(t, upgrade.RolledBackTarget(&settled.Spec, &settled.Status))
	require.Equal(t, "during-rollback", settled.Status.UpgradeRequests.LastHandledRetry)
	settled.Spec.Upgrade.BlueGreen.AutoPromote = false
	require.NoError(t, c.Update(ctx, settled))
	held := reconcileDiscard(t, c, cluster)
	require.Equal(t, settled.Status, held.Status)
	held.Spec.Upgrade.Requests.Retry = "after-rollback"
	require.NoError(t, c.Update(ctx, held))
	released := reconcileDiscard(t, c, cluster)
	require.Nil(t, released.Status.OperationLock)
	require.Equal(t, "after-rollback", released.Status.UpgradeRequests.LastHandledRetry)
	require.False(t, upgrade.RolledBackTarget(&released.Spec, &released.Status))
	require.Empty(t, released.Status.BlueGreen.OperationID)
	started := reconcileDiscard(t, c, cluster)
	require.NotNil(t, started.Status.OperationLock)
	require.NotEmpty(t, started.Status.BlueGreen.OperationID)
	require.NotEqual(t, cluster.Status.BlueGreen.OperationID, started.Status.BlueGreen.OperationID)
	require.Equal(t, api.PhaseDeployingGreen, started.Status.BlueGreen.Phase)
	require.Equal(t, settled.Status.Operations.Upgrade.Last, started.Status.Operations.Upgrade.Last)
	require.True(t, started.Status.BlueGreen.ManualPromotionRequired)
}

func TestRolledBackTargetReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		replace func(*api.OpenBaoCluster)
	}{
		{"version", func(c *api.OpenBaoCluster) { c.Spec.Version = "2.6.1" }},
		{"image", func(c *api.OpenBaoCluster) { c.Spec.Image = "other/openbao:2.5.0" }},
		{"replicas", func(c *api.OpenBaoCluster) { c.Spec.Replicas = 5 }},
		{"withdraw", func(c *api.OpenBaoCluster) { c.Spec.Version = c.Status.CurrentVersion; c.Spec.Image = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, c := rollbackFixture(t)
			settled := reconcileDiscard(t, c, cluster)
			tc.replace(settled)
			require.NoError(t, c.Update(t.Context(), settled))
			released := reconcileDiscard(t, c, settled)
			require.Nil(t, released.Status.OperationLock)
			require.Empty(t, released.Status.ControllerState.RolledBackRevision)
			require.Equal(t, settled.Status.Operations, released.Status.Operations)
			if tc.name == "withdraw" {
				released.Spec = cluster.Spec
				require.NoError(t, c.Update(t.Context(), released))
				started := reconcileDiscard(t, c, released)
				require.Equal(t, api.PhaseDeployingGreen, started.Status.BlueGreen.Phase)
			}
		})
	}
}

func TestRolledBackTargetRefusesStaleAcquisition(t *testing.T) {
	t.Parallel()
	cluster, c := rollbackFixture(t)
	saved := reconcileDiscard(t, c, cluster)
	stale := saved.DeepCopy()
	stale.Status.ControllerState = nil
	mgr := &Manager{client: c, reader: c, scheme: c.Scheme()}
	_, err := mgr.Reconcile(t.Context(), logr.Discard(), stale)
	require.ErrorContains(t, err, "committed release")
	require.Equal(t, saved.Status, reconcileDiscard(t, c, cluster).Status)
}

func TestRolledBackTargetCommitUsesCurrentRequest(t *testing.T) {
	t.Parallel()
	before, _ := rollbackFixture(t)
	after := before.DeepCopy()
	core.FinalizeBlueGreenTerminalState(after.Status.BlueGreen, false)
	after.Status.OperationLock = nil
	for _, replace := range []bool{false, true} {
		live := before.DeepCopy()
		live.Generation++
		live.Status.OperationLock = nil
		live.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "just-before-commit"}
		if replace {
			live.Spec.Version = before.Status.CurrentVersion
		}
		write := func(_ context.Context, _ *api.OpenBaoCluster,
			apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
			return apply(live)
		}
		outcome := upgrade.ReconcileResult{BlueGreen: &upgrade.BlueGreenObservation{Outcome: api.UpgradeRolledBack}}
		require.NoError(t, upgrade.CommitTransition(t.Context(), write, before, after, outcome))
		require.Equal(t, api.UpgradeRolledBack, live.Status.Operations.Upgrade.Last.Outcome)
		if replace {
			require.Nil(t, live.Status.ControllerState, "a withdrawal during cleanup must permit a later request")
			continue
		}
		require.Equal(t, "just-before-commit", live.Status.UpgradeRequests.LastHandledRetry)
		require.True(t, upgrade.RolledBackTarget(&live.Spec, &live.Status))
		observed := live.DeepCopy()
		observed.Generation++
		observed.Spec.Upgrade.Requests.Retry = "after-commit"
		retry := observed.DeepCopy()
		var ack upgrade.RequestAcknowledgements
		res, handled := reconcileRolledBackTarget(retry, &ack)
		require.True(t, handled)
		require.Positive(t, res.RequeueAfter)
		require.Equal(t, "after-commit", ack.Retry)
		// The request is withdrawn before the controller acknowledges it.
		live.Generation = observed.Generation + 1
		prior := live.Status.DeepCopy()
		err := upgrade.CommitTransition(t.Context(), write, observed, retry, upgrade.ReconcileResult{Acknowledgements: ack})
		require.ErrorContains(t, err, "changed before release")
		require.Equal(t, prior, &live.Status)
	}
}
