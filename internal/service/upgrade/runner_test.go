package upgrade

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/stretchr/testify/require"
)

func TestDispatchAcceptedUpgrade(t *testing.T) {
	failure := errors.New("workflow stopped")
	for _, tc := range []struct {
		name              string
		accepted, desired api.UpdateStrategyType
		delay             time.Duration
		err               error
	}{
		{"rolling with stale buttons", api.UpdateStrategyRollingUpdate, api.UpdateStrategyRollingUpdate, 0, nil},
		{"green waits for rolling", api.UpdateStrategyRollingUpdate, api.UpdateStrategyBlueGreen, time.Minute, nil},
		{"green failed", api.UpdateStrategyBlueGreen, api.UpdateStrategyBlueGreen, 0, failure},
		{"rolling waits for green", api.UpdateStrategyBlueGreen, api.UpdateStrategyRollingUpdate, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{}
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = tc.accepted
			cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: tc.desired, Requests: &api.UpgradeRequestConfig{Promote: "next", Rollback: "undo"}}
			if tc.accepted == api.UpdateStrategyRollingUpdate {
				cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "stable"}
				cluster.Status.Upgrade = &api.UpgradeProgress{TargetVersion: "2.7.4"}
			} else {
				cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseSyncing}
			}
			stored := cluster.DeepCopy()
			writes := 0
			var calls []api.UpdateStrategyType
			run := func(strategy api.UpdateStrategyType) Workflow {
				return func(_ context.Context, _ logr.Logger, obj *api.OpenBaoCluster) (ReconcileResult, error) {
					calls = append(calls, strategy)
					outcome := ReconcileResult{}
					if strategy == api.UpdateStrategyRollingUpdate {
						require.Empty(t, PendingRequests(stored))
						require.Equal(t, "stable", obj.Status.BlueGreen.BlueRevision)
					} else {
						pending := PendingRequests(obj)
						outcome.Acknowledgements = RequestAcknowledgements{Promote: pending.Promote, Rollback: pending.Rollback}
					}
					outcome.RequeueAfter = tc.delay
					return outcome, tc.err
				}
			}
			runner := Runner{Strategy: NewStrategyTransitionManager(nil), Rolling: run(api.UpdateStrategyRollingUpdate), BlueGreen: run(api.UpdateStrategyBlueGreen),
				Mutate: func(_ context.Context, observed *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
					writes++
					if err := apply(stored); err != nil {
						return err
					}
					observed.Status = *stored.Status.DeepCopy()
					return nil
				}}
			for range 2 {
				calls = nil
				result, err := runner.Reconcile(t.Context(), logr.Discard(), cluster)
				require.ErrorIs(t, err, tc.err)
				require.Equal(t, tc.delay, result.RequeueAfter)
				require.Equal(t, []api.UpdateStrategyType{tc.accepted}, calls)
				require.Empty(t, PendingRequests(stored))
				require.Equal(t, 1, writes, "a later pass must not reuse handled requests")
			}
		})
	}
}

func TestDispatchRequiresConsistentProgress(t *testing.T) {
	for name, setup := range map[string]func(*api.OpenBaoClusterStatus){
		"green still active": func(s *api.OpenBaoClusterStatus) { s.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseSyncing} },
		"green preparing": func(s *api.OpenBaoClusterStatus) {
			s.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, Commitment: &api.BlueGreenCommitment{BlueUID: "blue"}}
		},
		"rolling started": func(s *api.OpenBaoClusterStatus) {
			s.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			s.Upgrade = &api.UpgradeProgress{}
		},
		"rolling preparing": func(s *api.OpenBaoClusterStatus) {
			s.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			s.SetRollingPreparation(&api.RollingPreparation{Attempt: "started"})
		},
		"unknown": func(s *api.OpenBaoClusterStatus) { s.AcceptedUpgradeStrategy = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			c := &api.OpenBaoCluster{}
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			setup(&c.Status)
			r := Runner{Strategy: NewStrategyTransitionManager(nil)}
			_, err := r.Reconcile(t.Context(), logr.Discard(), c)
			require.ErrorContains(t, err, "conflicts with the accepted strategy")
		})
	}
}

func TestDispatchRecoveryAndCollection(t *testing.T) {
	c := &api.OpenBaoCluster{}
	c.Status.BreakGlass = &api.BreakGlassStatus{Active: true}
	var calls []string
	r := Runner{Strategy: NewStrategyTransitionManager(nil),
		BlueGreen: func(context.Context, logr.Logger, *api.OpenBaoCluster) (ReconcileResult, error) {
			calls = append(calls, "recovery")
			return ReconcileResult{}, nil
		},
		CollectSnapshots: func(context.Context, *api.OpenBaoCluster) error {
			calls = append(calls, "cleanup")
			return errors.New("unavailable")
		}}
	result, err := r.Reconcile(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, []string{"recovery", "cleanup"}, calls)
	require.Equal(t, time.Minute, result.RequeueAfter)
}

func TestStrategySelectionRequiresSameInstallation(t *testing.T) {
	before := &api.OpenBaoCluster{}
	before.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	decided := before.DeepCopy()
	decided.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"new preparation": func(c *api.OpenBaoCluster) {
			c.Status.SetRollingPreparation(&api.RollingPreparation{Attempt: "started"})
		},
		"new installation": func(c *api.OpenBaoCluster) {
			c.Status.EnsureInstallation().Voters = &api.InstalledPool{StatefulSetUID: "new"}
		},
		"new request": func(c *api.OpenBaoCluster) { c.Generation++ },
		"restore": func(c *api.OpenBaoCluster) {
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore}
		},
		"baseline":         func(c *api.OpenBaoCluster) { c.Status.CurrentVersion = "2.7.0" },
		"rolling progress": func(c *api.OpenBaoCluster) { c.Status.Upgrade = &api.UpgradeProgress{TargetVersion: "2.7.0"} },
	} {
		t.Run(name, func(t *testing.T) {
			live := before.DeepCopy()
			change(live)
			write := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				return apply(live)
			}
			err := CommitTransition(t.Context(), write, before, decided, ReconcileResult{})
			require.ErrorContains(t, err, "installation changed")
			require.Equal(t, api.UpdateStrategyRollingUpdate, live.Status.AcceptedUpgradeStrategy)
		})
	}
}
