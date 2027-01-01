package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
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

func (m *Manager) recordUpgradeCompletion(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, observed *openbaov1alpha1.UpgradeProgress,
) error {
	progress := cluster.Status.Upgrade.DeepCopy()
	if progress.CompletedAt == nil {
		completedAt := metav1.Now()
		progress.CompletedAt = &completedAt
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		current := obj.Status.Upgrade
		if current == nil || progress.TargetVersion == "" || !portworkload.CurrentRollingRequest(cluster, obj) ||
			!equality.Semantic.DeepEqual(current, observed) {
			return rollingAttemptChanged()
		}
		obj.Status.Upgrade = progress
		obj.Status.CurrentVersion = progress.TargetVersion
		return nil
	}); err != nil {
		return fmt.Errorf("failed to record rolling upgrade completion: %w", err)
	}
	if cluster.Status.Upgrade == nil || cluster.Status.Upgrade.ExecutionID != progress.ExecutionID ||
		cluster.Status.Upgrade.TargetVersion != progress.TargetVersion {
		return rollingAttemptChanged()
	}
	if cluster.Status.Upgrade.CompletedAt == nil || cluster.Status.CurrentVersion != progress.TargetVersion {
		return fmt.Errorf("rolling upgrade completion checkpoint was not persisted; install the matching OpenBaoCluster CRD")
	}
	return nil
}

// Forget a completed or withdrawn attempt only if it is still the recorded one.
func (m *Manager) clearRetiredUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	expected := cluster.Status.Upgrade.DeepCopy()
	// Completion and cancellation bypass snapshot preparation. Retain the
	// association before the queued upgrade can claim a generation-only Job.
	if err := m.bindRecordedSnapshot(ctx, cluster); err != nil {
		return err
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if expected == nil || !portworkload.CurrentRollingRequest(cluster, obj) ||
			!equality.Semantic.DeepEqual(obj.Status.Upgrade, expected) ||
			(expected.CompletedAt != nil && obj.Status.CurrentVersion != expected.TargetVersion) {
			return rollingAttemptChanged()
		}
		core.ClearUpgrade(&obj.Status)
		return nil
	}); err != nil {
		return fmt.Errorf("failed to clear retired rolling upgrade: %w", err)
	}
	if cluster.Status.Upgrade != nil {
		return rollingAttemptChanged()
	}
	return nil
}
