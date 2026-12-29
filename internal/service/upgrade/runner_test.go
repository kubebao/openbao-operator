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

func TestUpgradeCommitsBeforeNextWorkflow(t *testing.T) {
	failure := errors.New("workflow stopped")
	for _, tc := range []struct {
		name   string
		delay  time.Duration
		err    error
		follow bool
	}{
		{"success", 0, nil, true}, {"requeue", time.Minute, nil, false}, {"failure", 0, failure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{}
			stored := cluster.DeepCopy()
			writes, followed := 0, false
			runner := Runner{Strategy: NewStrategyTransitionManager(nil),
				BlueGreen: func(context.Context, logr.Logger, *api.OpenBaoCluster) (ReconcileResult, error) {
					cluster.Status.UpgradeRequests = nil
					outcome := ReconcileResult{Acknowledgements: RequestAcknowledgements{Promote: "next"}}
					outcome.RequeueAfter = tc.delay
					return outcome, tc.err
				},
				Rolling: func(context.Context, logr.Logger, *api.OpenBaoCluster) (ReconcileResult, error) {
					followed = true
					require.Equal(t, "next", stored.Status.UpgradeRequests.LastHandledPromote)
					return ReconcileResult{}, nil
				},
				Mutate: func(_ context.Context, observed *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
					writes++
					if err := apply(stored); err != nil {
						return err
					}
					observed.Status = *stored.Status.DeepCopy()
					return nil
				}}
			result, err := runner.Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.delay, result.RequeueAfter)
			require.Equal(t, tc.follow, followed)
			require.Equal(t, "next", stored.Status.UpgradeRequests.LastHandledPromote)
			require.Equal(t, 1, writes)
			runner.BlueGreen = runner.Rolling
			_, err = runner.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, 1, writes, "a later pass must not reuse the previous request")
		})
	}
}

func TestStrategySelectionRequiresSameInstallation(t *testing.T) {
	before := &api.OpenBaoCluster{}
	before.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	decided := before.DeepCopy()
	decided.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	for name, change := range map[string]func(*api.OpenBaoCluster){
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
			err := CommitTransition(t.Context(), write, before, decided, RequestAcknowledgements{})
			require.ErrorContains(t, err, "installation changed")
			require.Equal(t, api.UpdateStrategyRollingUpdate, live.Status.AcceptedUpgradeStrategy)
		})
	}
}
