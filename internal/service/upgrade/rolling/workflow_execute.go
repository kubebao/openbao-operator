package rolling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) reconcileUpgradeExecution(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	strategy string,
) (recon.Result, error) {
	// The accepted clock includes the reader rollout. A lost
	// publication cannot extend the attempt indefinitely.
	observed := cluster.Status.Upgrade.DeepCopy()
	if result, err := m.ensureReadReplicaPoolReadyForRollingUpgrade(ctx, logger, cluster); result.RequeueAfter > 0 || err != nil {
		if timeout := failUpgradeIfStartedTimeout(cluster, readerPublicationTimeout(cluster)); timeout != nil {
			m.recordUpgradeFailure(ctx, logger, cluster, observed, metrics, strategy,
				upgrade.ReasonPodNotReady, timeout.Error(), "Failed to persist reader timeout")
			return recon.Result{}, errors.Join(timeout, err)
		}
		return result, err
	}

	podStartTime := time.Now()
	readyToFinalize, err := m.performPodByPodUpgrade(ctx, logger, cluster, metrics)
	if err != nil {
		if errors.Is(err, errPartitionRetry) {
			logger.Info("Holding rolling upgrade until partition and Raft checks pass", "reason", err.Error(), "retryAfter", constants.RequeueShort)
			m.emitWarningEvent(cluster, upgrade.ReasonRollingPartitionRetry, "Holding rolling upgrade: %s", err.Error())
			return recon.Result{RequeueAfter: constants.RequeueShort}, nil
		}
		m.recordUpgradeFailure(ctx, logger, cluster, observed, metrics, strategy,
			upgrade.ReasonUpgradeFailed, err.Error(), "Failed to update status after upgrade failure")
		return recon.Result{}, err
	}
	if !readyToFinalize {
		return m.requeueAfterProgressPatch(ctx, cluster, observed, "failed to update upgrade progress")
	}

	return m.finalizeConvergedUpgrade(ctx, logger, cluster, observed, metrics, podStartTime)
}

func (m *Manager) finalizeConvergedUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	observed *openbaov1alpha1.UpgradeProgress,
	metrics *upgrade.Metrics,
	podStartTime time.Time,
) (recon.Result, error) {
	converged, err := m.waitForFinalizationConverged(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if !converged {
		return m.requeueAfterProgressPatch(ctx, cluster, observed, "failed to persist upgrade progress while waiting for convergence")
	}
	if cluster.Status.Upgrade.CurrentPartition != 0 {
		recordCompletedTargetPodUpgrade(logger, cluster, metrics, 0, podStartTime)
	}
	if err := m.recordUpgradeCompletion(ctx, cluster, observed); err != nil {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

func (m *Manager) finishPublishedUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	strategy string,
) (recon.Result, error) {
	// Completion can resume before normal lock acquisition. Keep the
	// checkpoint while another operation owns the installation.
	if lock := cluster.Status.OperationLock; lock != nil && !core.IsUpgradeOperationLockHeldByUs(lock) {
		return recon.Result{RequeueAfter: opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention)}, nil
	}
	progress := cluster.Status.Upgrade
	if cluster.Status.CurrentVersion != progress.TargetVersion {
		// Resume a completion recorded before Lifecycle owned the baseline.
		if progress.FromVersion != "" && cluster.Status.CurrentVersion != "" && progress.FromVersion != cluster.Status.CurrentVersion {
			return recon.Result{}, rollingAttemptChanged()
		}
		if err := m.recordUpgradeCompletion(ctx, cluster, progress); err != nil {
			return recon.Result{}, err
		}
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	// A completion checkpoint written by an older controller can still
	// identify a running step-down Job. Keep its identity until it retires.
	if err := m.retireStepDownJobs(ctx, logger, cluster, upgradeIdle); err != nil {
		if opslifecycle.IsLockHeld(err) {
			return recon.Result{RequeueAfter: opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention)}, nil
		}
		return recon.Result{}, err
	}

	fromVersion, toVersion := progress.FromVersion, progress.TargetVersion
	var duration float64
	if progress.StartedAt != nil {
		duration = progress.CompletedAt.Sub(progress.StartedAt.Time).Seconds()
	}
	if err := m.clearRetiredUpgrade(ctx, cluster, legacyCleanupRetry(cluster)); err != nil {
		return recon.Result{}, fmt.Errorf("failed to update status after completing upgrade: %w", err)
	}

	if metrics != nil {
		if duration > 0 {
			metrics.RecordDuration(duration, fromVersion, toVersion)
		}
		upgrade.SetTerminalProgressMetrics(metrics, upgrade.UpgradeStatusSuccess)
		metrics.IncrementSuccess(strategy)
	}
	logging.LogAuditEvent(logger, logging.EventUpgradeCompleted, upgrade.UpgradeCompletedAuditFields(cluster, strategy, toVersion))
	m.emitNormalEvent(cluster, upgrade.ReasonUpgradeComplete, upgrade.MessageUpgradeComplete, fromVersion, toVersion)
	logger.Info("Upgrade completed successfully", "version", toVersion, "duration", duration)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}

func (m *Manager) requeueAfterProgressPatch(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	observed *openbaov1alpha1.UpgradeProgress,
	errorMessage string,
) (recon.Result, error) {
	if err := m.patchUpgradeStatus(ctx, cluster, observed); err != nil {
		return recon.Result{}, fmt.Errorf("%s: %w", errorMessage, err)
	}
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
