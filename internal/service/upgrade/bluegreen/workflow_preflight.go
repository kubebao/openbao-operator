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

func (m *Manager) prepareWorkloads(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	acknowledgements *upgrade.RequestAcknowledgements,
) (bool, recon.Result, error) {
	if waiting, err := m.settleBlueVersion(ctx, logger, cluster); err != nil {
		return true, recon.Result{}, err
	} else if waiting {
		return true, requeueShort(), nil
	}

	if handled, result, err := m.settleValidationHook(ctx, logger, cluster); handled || err != nil {
		return true, result, err
	}

	if done, result := reconcileRolledBackTarget(cluster, acknowledgements); done {
		return true, result, nil
	}
	if handled, result, err := m.prepareUpgradeTarget(ctx, logger, cluster); handled || err != nil {
		return true, result, err
	}
	return m.ensureSteadyReadReplicasScaledDown(ctx, logger, cluster)
}

func (m *Manager) settleBlueVersion(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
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
		return m.checkIdleBlueTarget(ctx, logger, cluster)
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
	if core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) == openbaov1alpha1.PhaseIdle {
		return m.prepareIdleUpgrade(ctx, logger, cluster)
	}
	if blocked, result, err := m.acquireUpgradeLock(ctx, logger, cluster); blocked || err != nil {
		return true, result, err
	}
	if handled, result, err := m.maybeHandleTargetRevisionDrift(ctx, logger, cluster); handled || err != nil {
		return true, result, err
	}
	if changed, err := strengthenRequirements(cluster); changed || err != nil {
		return true, requeueShort(), err
	}
	return m.maybeAbortUpgrade(ctx, logger, cluster)
}

func (m *Manager) prepareIdleUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	// A replacement request can fail validation and release the lock.
	// Keep any accepted snapshot protected until its Job is terminal.
	running, err := m.reservedSnapshotRunning(ctx, cluster)
	if err != nil {
		return true, recon.Result{}, err
	}
	current := cluster.Status.CurrentVersion
	if current == "" || current == cluster.Spec.Version {
		if running {
			return true, requeueShort(), nil
		}
		if err := m.ensureIdleAndCleanupGreen(ctx, logger, cluster); err != nil {
			return true, recon.Result{}, err
		}
		if current == "" {
			logger.Info("Waiting for the initial version to be established")
			return true, requeueStandard(), nil
		}
		logger.V(1).Info("No upgrade needed", "currentVersion", current)
		return true, recon.Result{}, nil
	}

	if !running {
		if err := m.validateIdleUpgradeInputs(ctx, logger, cluster); err != nil {
			return true, recon.Result{}, err
		}
		// Holding a lock would prevent Workload from reducing Blue. Check
		// the population before acquisition and again at admission.
		if blue, err := m.blueForUpgrade(ctx, logger, cluster); err != nil || blue == nil {
			return true, requeueShort(), err
		}
	}
	if blocked, result, err := m.acquireUpgradeLock(ctx, logger, cluster); blocked || err != nil {
		return true, result, err
	}
	if running {
		return true, requeueShort(), nil
	}
	return false, recon.Result{}, nil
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

func (m *Manager) acquireUpgradeLock(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	phase := core.CurrentBlueGreenPhase(cluster.Status.BlueGreen)
	lockResult, err := core.AcquireUpgradeLockWithReaderIf(ctx, m.reader, m.client, logger, cluster, fmt.Sprintf("blue/green upgrade phase %s", phase), func(live *openbaov1alpha1.OpenBaoCluster) error {
		return upgrade.CheckGreenReservation(cluster, live)
	})
	if err != nil {
		return true, recon.Result{}, fmt.Errorf("failed to acquire upgrade operation lock: %w", err)
	}
	if lockResult.Blocked {
		err := lockResult.LockErr
		m.emitWarningEvent(cluster, upgrade.ReasonOperationLockBlocked, "Blue/green upgrade blocked by operation lock: %v", err)
		if phase != openbaov1alpha1.PhaseIdle {
			return true, recon.Result{}, fmt.Errorf("blue/green upgrade in progress but operation lock is held by another operation: %w", err)
		}
		logger.Info("Blue/green upgrade blocked by operation lock", "error", err.Error())
		return true, recon.Result{RequeueAfter: opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention)}, nil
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
func reconcileRolledBackTarget(cluster *openbaov1alpha1.OpenBaoCluster, ack *upgrade.RequestAcknowledgements) (bool, recon.Result) {
	state := cluster.Status.ControllerState
	if state == nil || state.RolledBackRevision == "" || core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) != openbaov1alpha1.PhaseIdle {
		return false, recon.Result{}
	}
	ack.Retry = upgrade.PendingRequests(cluster).Retry
	if ack.Retry == "" && upgrade.RolledBackTarget(&cluster.Spec, &cluster.Status) {
		return true, recon.Result{}
	}
	state.RolledBackRevision = ""
	return true, requeueShort()
}
