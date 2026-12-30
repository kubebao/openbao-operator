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
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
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

func (m *Manager) ensureBlueGreenStatus(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) {
	if m.workloadRuntime == nil {
		return
	}
	m.workloadRuntime.EnsureBlueGreenStatus(ctx, logger, cluster)
}

func (m *Manager) releaseUpgradeLockIfHeld(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return core.ReleaseUpgradeLockIfHeldWithReader(ctx, m.reader, m.client, logger, cluster)
}

func (m *Manager) finalizeUpgradeTerminalState(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	promoteGreenToBlue bool,
) error {
	// AdminOps also persists status on error. Keep the phase and its pinned
	// target intact if the release fails or its result is unknown.
	if err := m.releaseUpgradeLockIfHeld(ctx, logger, cluster); err != nil {
		return err
	}
	core.FinalizeBlueGreenTerminalState(cluster.Status.BlueGreen, promoteGreenToBlue)
	return nil
}

func (m *Manager) prepareBlueGreenReconcile(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	acknowledgements *upgrade.RequestAcknowledgements,
) (recon.Result, bool, error) {
	if m.acknowledgeCompletedUpgrade(ctx, logger, cluster) {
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

	if result, done, err := m.prepareUpgradeTarget(ctx, logger, cluster); done || err != nil {
		return result, true, err
	}

	if handled, res, err := m.maybeAbortUpgrade(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}

	if shouldWaitForSteadyReadReplicaDrain(cluster.Status.BlueGreen) {
		if result, waiting, err := m.ensureSteadyReadReplicasScaledDown(ctx, logger, cluster); waiting || err != nil {
			return result, true, err
		}
	}

	return recon.Result{}, false, nil
}

func (m *Manager) acknowledgeCompletedUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	// A restart can deliver the completion to AdminOps before Status. Avoid
	// inferring a different Blue from Pods while the handoff is pending.
	completed := upgrade.BlueGreenCompletionVersion(cluster)
	if reconcileVerifiedSpelling(&cluster.Status, completed) {
		return true
	}
	// Recovery from Pods is only for an installation without a committed
	// source. In particular, a reserved snapshot is still in Idle.
	if bg := cluster.Status.BlueGreen; completed == "" && (bg == nil || bg.Commitment == nil) {
		m.ensureBlueGreenStatus(ctx, logger, cluster)
		completed = upgrade.BlueGreenCompletionVersion(cluster)
	}
	if completed != "" {
		if cluster.Status.CurrentVersion != completed {
			return true
		}
		cluster.Status.BlueGreen.GreenVersion = ""
		// Commit the acknowledgement before handling a different request.
		// A recovered Pod label can omit the requested version's v prefix.
		if cluster.Spec.Version != completed || portworkload.DesiredStrategy(cluster) != portworkload.EffectiveStrategy(cluster) {
			return true
		}
	}

	return false
}

func (m *Manager) prepareUpgradeTarget(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, bool, error) {
	if handled, res, err := m.handleNoUpgradeNeeded(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}
	if err := m.validateIdleUpgradeInputs(ctx, logger, cluster); err != nil {
		return recon.Result{}, true, err
	}
	// A lock held while waiting for the requested population would prevent
	// Workload from reducing Blue. Check before acquiring and again at admission.
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) == openbaov1alpha1.PhaseIdle {
		if blue, err := m.blueForUpgrade(ctx, logger, cluster); err != nil || blue == nil {
			return requeueShort(), true, err
		}
	}
	if handled, res, err := m.maybeAcquireUpgradeLock(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}

	if handled, res, err := m.maybeHandleTargetRevisionDrift(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}

	// Idle checks the reserved target before applying its requirements.
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) == openbaov1alpha1.PhaseIdle {
		return recon.Result{}, false, nil
	}
	if changed, err := strengthenRequirements(cluster); changed || err != nil {
		return requeueShort(), true, err
	}

	return recon.Result{}, false, nil
}

func shouldWaitForSteadyReadReplicaDrain(status *openbaov1alpha1.BlueGreenStatus) bool {
	return core.CurrentBlueGreenPhase(status) != openbaov1alpha1.PhaseRestoringReadReplicas
}

func (m *Manager) validateIdleUpgradeInputs(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) != openbaov1alpha1.PhaseIdle {
		return nil
	}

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
	if !upgradeActive && (cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion == cluster.Spec.Version) {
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

func (m *Manager) handleNoUpgradeNeeded(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) != openbaov1alpha1.PhaseIdle {
		return false, recon.Result{}, nil
	}

	// Settle the accepted snapshot before validating any replacement
	// request. Validation can release the upgrade lock on error.
	if bg := cluster.Status.BlueGreen; bg != nil && bg.OperationID != "" && bg.PreUpgradeSnapshotJobName != "" {
		job, err := m.observeSnapshot(ctx, cluster)
		if err != nil {
			return true, recon.Result{}, err
		}
		if job == snapshot.JobStateRunning {
			if handled, res, err := m.maybeAcquireUpgradeLock(ctx, logger, cluster); handled || err != nil {
				return true, res, err
			}
			return true, requeueShort(), nil
		}
	}

	if cluster.Status.CurrentVersion == "" {
		logger.Info("CurrentVersion not yet set; waiting for initial version to be established")
		if err := m.ensureIdleAndCleanupGreen(ctx, logger, cluster); err != nil {
			return true, recon.Result{}, err
		}
		return true, requeueStandard(), nil
	}

	if cluster.Status.CurrentVersion == cluster.Spec.Version {
		logger.V(1).Info("No upgrade needed; CurrentVersion matches Spec.Version",
			"currentVersion", cluster.Status.CurrentVersion,
			"specVersion", cluster.Spec.Version)
		if err := m.ensureIdleAndCleanupGreen(ctx, logger, cluster); err != nil {
			return true, recon.Result{}, err
		}
		return true, recon.Result{}, nil
	}

	return false, recon.Result{}, nil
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
		if bg.Commitment == nil {
			return false, recon.Result{}, nil
		}
		target, err := m.resolveGreen(ctx, logger, cluster)
		if err != nil || target.hash == bg.Commitment.TargetHash {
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
