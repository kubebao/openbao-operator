package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	snapshothelpers "github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

func (m *Manager) reconcileExistingPreUpgradeBackupJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	job *batchv1.Job,
) (bool, error) {
	state := snapshothelpers.JobStateFromBatchJob(job)
	if portworkload.VersionPrefixDiffers(cluster) {
		if err := m.setSnapshotCleanup(ctx, job, keepSnapshot); err != nil {
			return false, err
		}
	}
	return snapshothelpers.ReconcileExistingJob(logger, job.Name, state, snapshothelpers.ExistingJobHandlers{
		OnFound: func(jobName string) {
			logger.Info("Found existing pre-upgrade backup job, checking status", "job", jobName)
		},
		OnRunning: func(jobName string) {
			logger.Info("Pre-upgrade backup job is still running", "job", jobName)
		},
		OnFailed: func(jobName string) (bool, error) {
			return m.handleFailedPreUpgradeBackupJob(ctx, logger, cluster, jobName)
		},
		OnSucceeded: func(jobName string) (bool, error) {
			m.recordSuccessfulPreUpgradeBackupJob(logger, cluster, jobName)
			return true, nil
		},
	})
}

// An older controller can leave a TTL on an unacknowledged Job. Update only
// the owned Job revision whose outcome we observed.
type snapshotCleanup int

const (
	keepSnapshot snapshotCleanup = iota
	expireSnapshot
	stopSupersededSnapshot
)

func (m *Manager) setSnapshotCleanup(ctx context.Context, job *batchv1.Job, action snapshotCleanup) error {
	// A TTL counts from completion. An older Job can already have a
	// TTL and still need a deadline to stop waiting for a worker.
	stop := action == stopSupersededSnapshot && ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0) != 1
	expire := action != keepSnapshot
	if !stop && expire == (job.Spec.TTLSecondsAfterFinished != nil) {
		return nil
	}
	before := job.DeepCopy()
	if !expire {
		job.Spec.TTLSecondsAfterFinished = nil
	} else if job.Spec.TTLSecondsAfterFinished == nil {
		job.Spec.TTLSecondsAfterFinished = ptr.To(int32(portbackup.JobTTLSeconds))
	}
	if stop {
		job.Spec.ActiveDeadlineSeconds = ptr.To(int64(1))
	}
	if err := m.client.Patch(ctx, job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("configure cleanup of pre-upgrade snapshot Job %s: %w", job.Name, err)
	}
	return nil
}

func (m *Manager) handleFailedPreUpgradeBackupJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
) (bool, error) {
	if portworkload.VersionPrefixDiffers(cluster) {
		m.emitWarningEvent(cluster, upgrade.ReasonPreUpgradeSnapshotFailed, "Pre-upgrade snapshot Job %s failed. Correct the cause before retrying.", jobName)
		return false, operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed,
			fmt.Errorf("pre-upgrade snapshot Job %s failed for generation %d. Correct the cause before retrying", jobName, cluster.Generation))
	}
	expectedJobName := m.backupJobName(cluster)
	failedCount, err := m.countFailedPreUpgradeBackupJobs(ctx, cluster, expectedJobName)
	if err != nil {
		return false, fmt.Errorf("failed to count failed backup jobs: %w", err)
	}

	maxRetries := upgrade.DefaultMaxPreUpgradeBackupRetries
	if failedCount >= maxRetries {
		logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotFailed, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"job":               jobName,
			"attempts":          fmt.Sprintf("%d", failedCount),
		})
		m.emitWarningEvent(cluster, upgrade.ReasonPreUpgradeSnapshotFailed, "Pre-upgrade snapshot failed after %d attempts; last Job was %s", failedCount, jobName)
		return false, operatorerrors.WithReason(
			upgrade.ReasonPreUpgradeBackupFailed,
			fmt.Errorf("pre-upgrade backup failed after %d attempts (max retries exceeded); manual intervention required", failedCount),
		)
	}

	logger.Info("Deleting failed pre-upgrade backup job for retry",
		"job", jobName,
		"attempt", failedCount+1,
		"maxRetries", maxRetries)
	if err := m.deletePreUpgradeBackupJob(ctx, cluster, jobName); err != nil {
		return false, fmt.Errorf("failed to delete failed backup job %s: %w", jobName, err)
	}

	logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotRetry, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"job":               jobName,
		"attempt":           fmt.Sprintf("%d", failedCount+1),
		"max_retries":       fmt.Sprintf("%d", maxRetries),
	})
	return false, nil
}

func (m *Manager) recordSuccessfulPreUpgradeBackupJob(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, jobName string) {
	logger.Info("Pre-upgrade backup job completed successfully", "job", jobName)
	logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotCompleted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"job":               jobName,
	})
	if cluster.Status.Upgrade == nil {
		m.emitNormalEvent(cluster, upgrade.ReasonPreUpgradeSnapshotCompleted, "Pre-upgrade snapshot completed successfully with Job %s", jobName)
	}
}
