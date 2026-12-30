package bluegreen

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Persist the candidate before starting its Job. Reentering Syncing resets
// the minimum wait and retry count for replacement Pods. A committed hook
// belongs to the old candidate and cannot be replayed or reused.
func beginSync(bg *openbaov1alpha1.BlueGreenStatus, binding string) (phaseOutcome, error) {
	if r := bg.ValidationHook; r != nil && r.Stage != openbaov1alpha1.BlueGreenValidationHookStagePrepared {
		return phaseOutcome{}, fmt.Errorf("the Green Pods changed after validation was committed. Roll back this upgrade")
	}
	bg.Commitment.SyncBinding = binding
	return advance(openbaov1alpha1.PhaseSyncing), nil
}

func (m *Manager) ensureMinimumSyncDuration(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	minDuration, err := syncDuration(verification(cluster).MinSyncDuration)
	if err != nil {
		return phaseOutcome{}, true, err
	}
	if commit := cluster.Status.BlueGreen.Commitment; commit != nil {
		minimum, err := syncDuration(commit.MinSyncDuration)
		if err != nil {
			return phaseOutcome{}, true, err
		}
		minDuration = max(minimum, minDuration)
	}
	if minDuration == 0 {
		return phaseOutcome{}, false, nil
	}
	if cluster.Status.BlueGreen.StartTime == nil {
		return phaseOutcome{}, true, fmt.Errorf("StartTime is nil in Syncing phase")
	}

	elapsed := time.Since(cluster.Status.BlueGreen.StartTime.Time)
	if elapsed >= minDuration {
		return phaseOutcome{}, false, nil
	}

	logger.Info("Waiting for MinSyncDuration", "elapsed", elapsed, "minDuration", minDuration)
	return requeueAfterOutcome(minDuration - elapsed), true, nil
}

func (m *Manager) ensurePrePromotionHookComplete(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	if cluster == nil || cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, true, fmt.Errorf("blue/green status is required")
	}

	hook := verification(cluster).PrePromotionHook
	if hook == nil && cluster.Status.BlueGreen.ValidationHook == nil {
		return phaseOutcome{}, false, nil
	}

	hookResult, receiptAdvanced, err := m.reconcilePrePromotionHookJob(ctx, logger, cluster, hook)
	if err != nil {
		return phaseOutcome{}, true, fmt.Errorf("failed to reconcile pre-promotion hook Job: %w", err)
	}
	if receiptAdvanced || hookResult == nil {
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}
	policy, _ := permittedRollback(cluster)
	hookDecision, err := prePromotionHookDecision(policy, hookResult, "pre-promotion hook failed")
	if err != nil {
		return phaseOutcome{}, true, err
	}
	if !hookDecision.Handled {
		logger.Info("Pre-promotion hook completed successfully", "job", hookResult.Name)
		return phaseOutcome{}, false, nil
	}

	if hookResult.Running {
		logger.Info("Pre-promotion hook job is in progress", "job", hookResult.Name)
	}
	if hookResult.Failed {
		logger.Info("Pre-promotion hook job failed", "job", hookResult.Name)
	}
	return hookDecision.Outcome, true, nil
}
