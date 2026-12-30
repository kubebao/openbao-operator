package upgrade

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// Workflow runs a strategy and reports the requests it handled during this pass.
type Workflow func(context.Context, logr.Logger, *api.OpenBaoCluster) (ReconcileResult, error)

// Runner accepts a strategy before dispatching its workflow. Snapshot
// collection stays independent so a strategy change cannot strand old Jobs.
type Runner struct {
	Strategy           *StrategyTransitionManager
	BlueGreen, Rolling Workflow
	CollectSnapshots   func(context.Context, *api.OpenBaoCluster) error
	Mutate             adminops.StatusMutator
}

func (r Runner) Reconcile(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) (recon.Result, error) {
	original := cluster.DeepCopy()
	result, err := r.Strategy.Reconcile(ctx, logger, cluster)
	var run Workflow
	var selection ReconcileResult
	if err == nil && result.RequeueAfter == 0 {
		run, selection, err = r.selectWorkflow(cluster)
	}
	if saveErr := CommitTransition(ctx, r.Mutate, original, cluster, selection); saveErr != nil {
		return recon.Result{}, fmt.Errorf("commit upgrade strategy: %w", errors.Join(err, saveErr))
	}
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}

	original = cluster.DeepCopy()
	outcome, runErr := run(ctx, logger, cluster)
	if saveErr := CommitTransition(ctx, r.Mutate, original, cluster, outcome); saveErr != nil {
		return recon.Result{}, fmt.Errorf("commit upgrade progress: %w", errors.Join(runErr, saveErr))
	}
	if runErr == nil && outcome.RequeueAfter <= 0 && !original.Status.OperationLock.SameReservation(cluster.Status.OperationLock) {
		outcome.RequeueAfter = constants.RequeueShort
	}
	if r.CollectSnapshots != nil {
		outcome.RequeueAfter = r.collect(ctx, logger, cluster, outcome.RequeueAfter)
	}
	return outcome.Result, runErr
}

func (r Runner) collect(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, delay time.Duration) time.Duration {
	if err := r.CollectSnapshots(ctx, c); err != nil {
		logger.Error(err, "Failed to schedule cleanup of pre-upgrade snapshot Jobs")
		if delay <= 0 || delay > time.Minute {
			return time.Minute
		}
	}
	return delay
}

func (r Runner) selectWorkflow(c *api.OpenBaoCluster) (Workflow, ReconcileResult, error) {
	// Rollback owns recovery acknowledgements, including old holds that
	// predate the accepted strategy field.
	if c.Status.BreakGlass != nil && c.Status.BreakGlass.Active {
		return r.BlueGreen, ReconcileResult{}, nil
	}
	switch portworkload.EffectiveStrategy(c) {
	case api.UpdateStrategyBlueGreen:
		if c.Status.Upgrade == nil && c.Status.RollingPreparation() == nil {
			return r.BlueGreen, ReconcileResult{}, nil
		}
	case api.UpdateStrategyRollingUpdate:
		bg := c.Status.BlueGreen
		if idleGreen(bg) {
			core.ClearSettledRollback(bg)
			// Settle stale decisions before rolling can commit its own checkpoints.
			pending := PendingRequests(c)
			return r.Rolling, ReconcileResult{
				Acknowledgements: RequestAcknowledgements{Promote: pending.Promote, Rollback: pending.Rollback},
				BlueGreen:        &BlueGreenObservation{},
			}, nil
		}
	}
	return nil, ReconcileResult{}, fmt.Errorf("upgrade progress conflicts with the accepted strategy %q", c.Status.AcceptedUpgradeStrategy)
}

func idleGreen(bg *api.BlueGreenStatus) bool {
	return bg == nil || bg.Commitment == nil && (bg.Phase == "" || bg.Phase == api.PhaseIdle)
}
