package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) finishPublishedUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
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

	fromVersion, toVersion := progress.FromVersion, progress.TargetVersion
	var duration float64
	if progress.StartedAt != nil {
		duration = progress.CompletedAt.Sub(progress.StartedAt.Time).Seconds()
	}
	if err := m.clearRetiredUpgrade(ctx, cluster); err != nil {
		return recon.Result{}, fmt.Errorf("failed to update status after completing upgrade: %w", err)
	}

	metrics := metricsFor(cluster)
	if duration > 0 {
		metrics.RecordDuration(duration, fromVersion, toVersion)
	}
	upgrade.SetTerminalProgressMetrics(metrics, upgrade.UpgradeStatusSuccess)
	metrics.IncrementSuccess()
	logging.LogAuditEvent(logger, logging.EventUpgradeCompleted, upgrade.UpgradeCompletedAuditFields(cluster, toVersion))
	m.emitNormalEvent(cluster, upgrade.ReasonUpgradeComplete, upgrade.MessageUpgradeComplete, fromVersion, toVersion)
	logger.Info("Upgrade completed successfully", "version", toVersion, "duration", duration)
	return recon.Result{RequeueAfter: constants.RequeueShort}, nil
}
