package bluegreen

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) shouldReconcileBlueGreen(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
		logger.V(1).Info("UpdateStrategy is not BlueGreen; skipping blue/green upgrade reconciliation",
			"requestedStrategy", portworkload.DesiredStrategy(cluster),
			"acceptedStrategy", cluster.Status.AcceptedUpgradeStrategy)
		return false
	}
	return true
}

func (m *Manager) prepareBlueGreenReconcile(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	acknowledgements *upgrade.RequestAcknowledgements,
) (recon.Result, bool, error) {
	if completed, err := m.acknowledgeCompletedUpgrade(ctx, cluster); err != nil {
		return recon.Result{}, true, err
	} else if completed {
		return requeueShort(), true, nil
	}
	if waiting, err := m.checkIdleBlueTarget(ctx, logger, cluster); err != nil {
		return recon.Result{}, true, err
	} else if waiting {
		return requeueShort(), true, nil
	}

	if handled, result, err := m.settleValidationHook(ctx, logger, cluster); handled || err != nil {
		return result, true, err
	}

	if result, done := reconcileRolledBackTarget(cluster, acknowledgements); done {
		return result, true, nil
	}
	if handled, result, err := m.prepareUpgradeTarget(ctx, logger, cluster); handled || err != nil {
		return result, true, err
	}
	if shouldWaitForSteadyReadReplicaDrain(cluster.Status.BlueGreen) {
		return m.ensureSteadyReadReplicasScaledDown(ctx, logger, cluster)
	}

	return recon.Result{}, false, nil
}

func (m *Manager) acknowledgeCompletedUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	// A restart can deliver the completion to AdminOps before Status. Avoid
	// inferring a different Blue from Pods while the handoff is pending.
	completed := upgrade.BlueGreenCompletionVersion(cluster)
	if reconcileVerifiedSpelling(&cluster.Status, completed) {
		return true, nil
	}
	// Recovery from Pods is only for an installation without a committed
	// source. In particular, a reserved snapshot is still in Idle.
	bg := cluster.Status.BlueGreen
	if completed == "" && m.workloadRuntime != nil && (bg == nil || bg.Commitment == nil) {
		if err := m.workloadRuntime.EnsureBlueGreenStatus(ctx, cluster); err != nil {
			return false, err
		}
		completed = upgrade.BlueGreenCompletionVersion(cluster)
	}
	if completed == "" {
		return false, nil
	}
	if cluster.Status.CurrentVersion != completed {
		return true, nil
	}

	// Commit the acknowledgement before handling a different request.
	// A recovered Pod label can omit the requested version's v prefix.
	cluster.Status.BlueGreen.GreenVersion = ""
	return cluster.Spec.Version != completed || portworkload.DesiredStrategy(cluster) != portworkload.EffectiveStrategy(cluster), nil
}

func (m *Manager) prepareUpgradeTarget(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (bool, recon.Result, error) {
	idle := core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) == openbaov1alpha1.PhaseIdle
	if idle {
		if handled, result, err := m.handleNoUpgradeNeeded(ctx, logger, cluster); handled || err != nil {
			return true, result, err
		}
		if err := m.validateIdleUpgradeInputs(ctx, logger, cluster); err != nil {
			return true, recon.Result{}, err
		}
		// Holding a lock would prevent Workload from reducing Blue. Check
		// the population before acquisition and again at admission.
		if blue, err := m.blueForUpgrade(ctx, logger, cluster); err != nil || blue == nil {
			return true, requeueShort(), err
		}
	}

	// Idle checks the reserved target and requirements at admission.
	handled, result, err := m.maybeAcquireUpgradeLock(ctx, logger, cluster)
	if handled || err != nil || idle {
		return handled, result, err
	}
	if handled, result, err := m.maybeHandleTargetRevisionDrift(ctx, logger, cluster); handled || err != nil {
		return true, result, err
	}
	if changed, err := strengthenRequirements(cluster); changed || err != nil {
		return true, requeueShort(), err
	}
	return m.maybeAbortUpgrade(ctx, logger, cluster)
}

func shouldWaitForSteadyReadReplicaDrain(status *openbaov1alpha1.BlueGreenStatus) bool {
	return core.CurrentBlueGreenPhase(status) != openbaov1alpha1.PhaseRestoringReadReplicas
}

func (m *Manager) validateIdleUpgradeInputs(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, cluster.Spec.Version)
	if err == nil {
		err = upgrade.ValidateImageRefMatchesVersion(cluster.Spec.Version, cluster.Spec.Image)
	}
	if err != nil && core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		return errors.Join(err, m.abandonIdleUpgrade(ctx, logger, cluster))
	}
	return err
}

func (m *Manager) maybeAcquireUpgradeLock(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	phase := core.CurrentBlueGreenPhase(cluster.Status.BlueGreen)
	upgradeActive := phase != openbaov1alpha1.PhaseIdle
	if !upgradeActive && !upgradeRequested(cluster) {
		return false, recon.Result{}, nil
	}
	lockResult, err := core.AcquireUpgradeLockWithReaderIf(ctx, m.reader, m.client, logger, cluster, fmt.Sprintf("blue/green upgrade phase %s", phase), func(live *openbaov1alpha1.OpenBaoCluster) error {
		return upgrade.CheckGreenReservation(cluster, live)
	})
	if err != nil {
		return true, recon.Result{}, fmt.Errorf("failed to acquire upgrade operation lock: %w", err)
	}
	if lockResult.Blocked {
		err := lockResult.LockErr
		m.emitWarningEvent(cluster, upgrade.ReasonOperationLockBlocked, "Blue/green upgrade blocked by operation lock: %v", err)
		if upgradeActive {
			return true, recon.Result{}, fmt.Errorf("blue/green upgrade in progress but operation lock is held by another operation: %w", err)
		}
		logger.Info("Blue/green upgrade blocked by operation lock", "error", err.Error())
		return true, recon.Result{RequeueAfter: opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention)}, nil
	}
	return false, recon.Result{}, nil
}

func upgradeRequested(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Status.CurrentVersion != "" && cluster.Status.CurrentVersion != cluster.Spec.Version
}

func (m *Manager) handleNoUpgradeNeeded(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	// Settle the accepted snapshot before validating any replacement
	// request. Validation can release the upgrade lock on error.
	running, err := m.reservedSnapshotRunning(ctx, cluster)
	if err != nil {
		return true, recon.Result{}, err
	}
	if running {
		if handled, result, err := m.maybeAcquireUpgradeLock(ctx, logger, cluster); handled || err != nil {
			return true, result, err
		}
		return true, requeueShort(), nil
	}
	if upgradeRequested(cluster) {
		return false, recon.Result{}, nil
	}

	var result recon.Result
	if cluster.Status.CurrentVersion == "" {
		logger.Info("CurrentVersion not yet set; waiting for initial version to be established")
		result = requeueStandard()
	} else {
		logger.V(1).Info("No upgrade needed; CurrentVersion matches Spec.Version",
			"currentVersion", cluster.Status.CurrentVersion,
			"specVersion", cluster.Spec.Version)
	}
	if err := m.ensureIdleAndCleanupGreen(ctx, logger, cluster); err != nil {
		return true, recon.Result{}, err
	}
	return true, result, nil
}

func (m *Manager) ensureIdleAndCleanupGreen(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Status.BlueGreen == nil {
		return nil
	}

	if cluster.Status.BlueGreen.GreenRevision != "" {
		if err := m.cleanupGreenStatefulSet(ctx, logger, cluster); err != nil {
			return fmt.Errorf("failed to cleanup Green StatefulSet: %w", err)
		}
	}

	return m.abandonIdleUpgrade(ctx, logger, cluster)
}

// A new target can replace a disposable candidate. After acceptance the
// operator must resolve the approved cutover, even if Git changes again.
// Older operations retain the recovery direction they started with.
func (m *Manager) maybeHandleTargetRevisionDrift(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.GreenRevision == "" {
		return false, recon.Result{}, nil
	}
	direction := upgrade.RecoveryForPhase(bg.Phase)
	if direction != upgrade.DiscardCandidate && (direction != upgrade.RestoreSource || bg.Commitment != nil) {
		return false, recon.Result{}, nil
	}
	if bg.GreenRevision == upgrade.RequestedGreenRevision(&cluster.Spec) {
		current, err := m.sameGreenTarget(ctx, logger, cluster)
		if err != nil || current {
			return false, recon.Result{}, err
		}
	}
	result, err := m.recoverUpgrade(logger, cluster, upgrade.ReasonVersionMismatch)
	return true, result, err
}

func (m *Manager) maybeAbortUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	shouldAbort, err := m.checkAbortConditions(ctx, logger, cluster)
	if err != nil {
		return true, recon.Result{}, fmt.Errorf("failed to check abort conditions: %w", err)
	}
	if !shouldAbort {
		return false, recon.Result{}, nil
	}
	result, err := m.recoverUpgrade(logger, cluster, "Green Pod failed before promotion")
	return true, result, err
}

// Hold an unchanged target without an operation lock. Commit the release
// and any retry receipt before a later pass can drain readers or run a Job.
func reconcileRolledBackTarget(cluster *openbaov1alpha1.OpenBaoCluster, ack *upgrade.RequestAcknowledgements) (recon.Result, bool) {
	state := cluster.Status.ControllerState
	if state == nil || state.RolledBackRevision == "" || core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) != openbaov1alpha1.PhaseIdle {
		return recon.Result{}, false
	}
	ack.Retry = upgrade.PendingRequests(cluster).Retry
	if ack.Retry == "" && upgrade.RolledBackTarget(&cluster.Spec, &cluster.Status) {
		return recon.Result{}, true
	}
	state.RolledBackRevision = ""
	return requeueShort(), true
}
