package upgrade

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Workflow runs a strategy and reports the requests it handled during this pass.
type Workflow func(context.Context, logr.Logger, *api.OpenBaoCluster) (ReconcileResult, error)

// Runner commits each decision before another workflow can replace its
// observation. An interrupted pass resumes from the last committed decision.
type Runner struct {
	Strategy           *StrategyTransitionManager
	BlueGreen, Rolling Workflow
	Mutate             adminops.StatusMutator
}

func (r Runner) Reconcile(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) (recon.Result, error) {
	original := cluster.DeepCopy()
	result, err := r.Strategy.Reconcile(ctx, logger, cluster)
	if saveErr := CommitTransition(ctx, r.Mutate, original, cluster, ReconcileResult{}); saveErr != nil {
		return recon.Result{}, fmt.Errorf("commit upgrade strategy: %w", errors.Join(err, saveErr))
	}
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	// BlueGreen also handles recovery and stale requests. Rolling also
	// schedules completed snapshot Jobs for collection on idle passes.
	for _, run := range [...]Workflow{r.BlueGreen, r.Rolling} {
		original = cluster.DeepCopy()
		outcome, runErr := run(ctx, logger, cluster)
		if saveErr := CommitTransition(ctx, r.Mutate, original, cluster, outcome); saveErr != nil {
			return recon.Result{}, fmt.Errorf("commit upgrade progress: %w", errors.Join(runErr, saveErr))
		}
		if outcome.BlueGreen != nil && portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyBlueGreen {
			NewMetrics(cluster.Namespace, cluster.Name).observeBlueGreen(&original.Status, &cluster.Status, outcome.BlueGreen.Outcome)
		}
		if runErr != nil || outcome.RequeueAfter > 0 {
			return outcome.Result, runErr
		}
		if !original.Status.OperationLock.SameReservation(cluster.Status.OperationLock) {
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
	}
	return recon.Result{}, nil
}
