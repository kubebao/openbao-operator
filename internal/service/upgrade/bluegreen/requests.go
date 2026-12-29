package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func blueGreenPhaseString(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster.Status.BlueGreen == nil {
		return "nil"
	}
	return string(cluster.Status.BlueGreen.Phase)
}

func (m *Manager) handleManualRollbackRequest(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements *upgrade.RequestAcknowledgements) (bool, recon.Result, error) {
	if !upgrade.RollbackRequestPending(cluster) {
		return false, recon.Result{}, nil
	}

	rollbackRequest := upgrade.RollbackRequestValue(cluster)

	if cluster.Status.BlueGreen == nil || cluster.Status.BlueGreen.Phase == openbaov1alpha1.PhaseIdle {
		acknowledgements.Rollback = rollbackRequest
		logger.Info("Ignoring rollback request because no blue/green upgrade is active",
			"rollbackRequest", rollbackRequest,
			"rollbackRequestField", upgrade.RequestRollbackFieldPath)
		return false, recon.Result{}, nil
	}

	recovery := upgrade.RecoveryForPhase(cluster.Status.BlueGreen.Phase)
	if recovery == upgrade.RecoveryUnknown {
		return true, recon.Result{}, fmt.Errorf("unknown blue/green phase: %s", cluster.Status.BlueGreen.Phase)
	}
	if recovery == upgrade.RecoveryUnderway {
		acknowledgements.Rollback = rollbackRequest
		logger.Info("Ignoring rollback request because rollback is already in progress",
			"rollbackRequest", rollbackRequest,
			"phase", cluster.Status.BlueGreen.Phase,
			"rollbackRequestField", upgrade.RequestRollbackFieldPath)
		return false, recon.Result{}, nil
	}

	if recovery == upgrade.CompleteTarget {
		acknowledgements.Rollback = rollbackRequest
		m.emitWarningEvent(cluster, ReasonRollbackRefused,
			"Blue/green rollback request via %s refused in phase %s because Blue peer removal has started",
			upgrade.RequestRollbackFieldPath, cluster.Status.BlueGreen.Phase)
		logger.Info("Ignoring rollback request because Blue peer removal has started",
			"rollbackRequest", rollbackRequest,
			"phase", cluster.Status.BlueGreen.Phase,
			"rollbackRequestField", upgrade.RequestRollbackFieldPath)
		return false, recon.Result{}, nil
	}

	logger.Info("Manual rollback requested",
		"rollbackRequest", rollbackRequest,
		"phase", cluster.Status.BlueGreen.Phase,
		"rollbackRequestField", upgrade.RequestRollbackFieldPath)

	if recovery == upgrade.DiscardCandidate {
		if err := m.abortUpgrade(ctx, logger, cluster); err != nil {
			return false, recon.Result{}, fmt.Errorf("failed to abort upgrade via %s: %w", upgrade.RequestRollbackFieldPath, err)
		}
		acknowledgements.Rollback = rollbackRequest
		return true, recon.Result{}, nil
	}

	result, err := m.triggerRollback(logger, cluster, fmt.Sprintf("manual rollback request via %s", upgrade.RequestRollbackFieldPath))
	if err == nil {
		acknowledgements.Rollback = rollbackRequest
	}
	return true, result, err
}
