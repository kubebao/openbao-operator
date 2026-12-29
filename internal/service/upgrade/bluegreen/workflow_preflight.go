package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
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
	if err := upgrade.EnsureUpgradeServiceAccount(ctx, m.client, cluster, constants.FieldOwnerOpenBaoOperator); err != nil {
		return recon.Result{}, false, fmt.Errorf("failed to ensure upgrade ServiceAccount: %w", err)
	}

	// A restart can deliver the completion to AdminOps before Status. Avoid
	// inferring a different Blue from Pods while the handoff is pending.
	completed := upgrade.BlueGreenCompletionVersion(cluster)
	if reconcileVerifiedSpelling(&cluster.Status, completed) {
		return requeueShort(), true, nil
	}
	if completed == "" {
		m.ensureBlueGreenStatus(ctx, logger, cluster)
		completed = upgrade.BlueGreenCompletionVersion(cluster)
	}
	if completed != "" {
		if cluster.Status.CurrentVersion != completed {
			return requeueShort(), true, nil
		}
		cluster.Status.BlueGreen.GreenVersion = ""
		// Commit the acknowledgement before handling a different request.
		// A recovered Pod label can omit the requested version's v prefix.
		if cluster.Spec.Version != completed || portworkload.DesiredStrategy(cluster) != portworkload.EffectiveStrategy(cluster) {
			return requeueShort(), true, nil
		}
	}

	if waiting, err := m.checkIdleBlueTarget(ctx, logger, cluster); err != nil {
		return recon.Result{}, true, err
	} else if waiting {
		return requeueShort(), true, nil
	}

	if handled, result, err := m.reconcileValidationHookOutsideSyncing(ctx, logger, cluster); handled || err != nil {
		return result, true, err
	}

	m.handleUnexpectedPromoteRequest(logger, cluster, acknowledgements)
	if result, done := reconcileRolledBackTarget(cluster, acknowledgements); done {
		return result, true, nil
	}

	if handled, res, err := m.maybeAcquireUpgradeLock(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}

	if handled, res, err := m.handleNoUpgradeNeeded(ctx, logger, cluster); handled || err != nil {
		return res, true, err
	}

	if handled, res, err := m.maybeHandleTargetRevisionDrift(logger, cluster); handled || err != nil {
		return res, true, err
	}

	if err := m.validateIdleUpgradeInputs(ctx, logger, cluster); err != nil {
		return recon.Result{}, true, err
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

func shouldWaitForSteadyReadReplicaDrain(status *openbaov1alpha1.BlueGreenStatus) bool {
	return core.CurrentBlueGreenPhase(status) != openbaov1alpha1.PhaseRestoringReadReplicas
}

func (m *Manager) handleUnexpectedPromoteRequest(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements *upgrade.RequestAcknowledgements) {
	promoteRequest := upgrade.PendingRequests(cluster).Promote
	if promoteRequest == "" {
		return
	}
	if bg := cluster.Status.BlueGreen; bg != nil && bg.Phase == openbaov1alpha1.PhaseSyncing && bg.ManualPromotionRequired {
		return
	}

	acknowledgements.Promote = promoteRequest
	logger.Info("Ignoring promote request because no held blue/green upgrade is waiting for approval",
		"promoteRequest", promoteRequest,
		"promoteRequestField", upgrade.RequestPromoteFieldPath)
}

func (m *Manager) validateIdleUpgradeInputs(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) != openbaov1alpha1.PhaseIdle {
		return nil
	}

	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, cluster.Spec.Version); err != nil {
		return core.ReleaseUpgradeLockOnErrorIfHeldWithReader(ctx, m.reader, m.client, logger, cluster, true, err, "")
	}
	if err := upgrade.ValidateImageRefMatchesVersion(cluster.Spec.Version, cluster.Spec.Image); err != nil {
		return core.ReleaseUpgradeLockOnErrorIfHeldWithReader(ctx, m.reader, m.client, logger, cluster, true, err, "")
	}

	return nil
}

func (m *Manager) maybeAcquireUpgradeLock(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	phase := core.CurrentBlueGreenPhase(cluster.Status.BlueGreen)
	upgradeActive := phase != openbaov1alpha1.PhaseIdle
	if !upgradeActive && (cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion == cluster.Spec.Version) {
		return false, recon.Result{}, nil
	}
	lockResult, err := core.AcquireUpgradeLockWithReaderIf(ctx, m.reader, m.client, logger, cluster, fmt.Sprintf("blue/green upgrade phase %s", phase), func(live *openbaov1alpha1.OpenBaoCluster) error {
		// A cached idle observation can predate the rollback receipt.
		if state := live.Status.ControllerState; state != nil && state.RolledBackRevision != "" {
			return fmt.Errorf("blue/green retry requires a committed release")
		}
		return nil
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

	core.ResetBlueGreenTransientState(cluster.Status.BlueGreen)
	return m.releaseUpgradeLockIfHeld(ctx, logger, cluster)
}

// maybeHandleTargetRevisionDrift unwinds an in-flight blue/green upgrade when
// the desired Green revision changes mid-upgrade. This prevents the operator
// from silently continuing an outdated target after spec.version/image/replicas
// were changed by the user.
func (m *Manager) maybeHandleTargetRevisionDrift(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	if cluster.Status.BlueGreen == nil {
		return false, recon.Result{}, nil
	}

	recovery := upgrade.RecoveryForPhase(cluster.Status.BlueGreen.Phase)
	if recovery == upgrade.RecoveryIdle || recovery == upgrade.RecoveryUnderway {
		return false, recon.Result{}, nil
	}

	if cluster.Status.BlueGreen.GreenRevision == "" {
		return false, recon.Result{}, nil
	}

	desiredGreenRevision := upgrade.RequestedGreenRevision(&cluster.Spec)
	if cluster.Status.BlueGreen.GreenRevision == desiredGreenRevision {
		return false, recon.Result{}, nil
	}

	if recovery == upgrade.CompleteTarget {
		logger.Info("Spec drift detected after Blue peer removal started; completing current target before re-evaluating",
			"phase", cluster.Status.BlueGreen.Phase,
			"activeGreenRevision", cluster.Status.BlueGreen.GreenRevision,
			"desiredGreenRevision", desiredGreenRevision)
		return false, recon.Result{}, nil
	}

	logger.Info("Spec drift detected during blue/green upgrade; unwinding current target before re-evaluating",
		"phase", cluster.Status.BlueGreen.Phase,
		"activeGreenRevision", cluster.Status.BlueGreen.GreenRevision,
		"desiredGreenRevision", desiredGreenRevision,
		"currentVersion", cluster.Status.CurrentVersion,
		"targetVersion", cluster.Spec.Version)

	result, err := m.recoverUpgrade(logger, cluster, upgrade.ReasonVersionMismatch)
	if err != nil {
		return true, recon.Result{}, err
	}
	if result == (recon.Result{}) {
		return true, requeueShort(), nil
	}
	return true, result, nil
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
