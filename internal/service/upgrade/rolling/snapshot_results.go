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
	if err := m.setSnapshotCleanup(ctx, job, keepSnapshot); err != nil {
		return false, err
	}
	switch state {
	case snapshothelpers.JobStateFailed:
		logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotFailed, map[string]string{
			"cluster_namespace": cluster.Namespace, "cluster_name": cluster.Name, "job": job.Name,
		})
		m.emitWarningEvent(cluster, upgrade.ReasonPreUpgradeSnapshotFailed, "Pre-upgrade snapshot Job %s failed. Correct the cause before retrying.", job.Name)
		return false, operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed, fmt.Errorf("pre-upgrade snapshot Job %s failed for generation %d. Correct the cause before retrying", job.Name, cluster.Generation))
	case snapshothelpers.JobStateSucceeded:
		m.recordSuccessfulPreUpgradeBackupJob(logger, cluster, job.Name)
		return true, nil
	case snapshothelpers.JobStateRunning, snapshothelpers.JobStateNone:
		return false, nil
	}
	return false, fmt.Errorf("unexpected snapshot state %q", state)
}

// An older controller can leave a TTL on an unacknowledged Job. Update only
// the owned Job revision whose outcome we observed.
type snapshotCleanup int

const (
	keepSnapshot snapshotCleanup = iota
	expireSnapshot
	stopSupersededSnapshot
	drainReservedSnapshot
	discardSupersededSnapshot
)

func (m *Manager) setSnapshotCleanup(ctx context.Context, job *batchv1.Job, action snapshotCleanup) error {
	// A TTL counts from completion. An older Job can already have a
	// TTL and still need a deadline to stop waiting for a worker.
	stop := (action == stopSupersededSnapshot || action == drainReservedSnapshot) && ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0) != 1
	expire := action == expireSnapshot || action == stopSupersededSnapshot || action == discardSupersededSnapshot
	if !stop && expire == (job.Spec.TTLSecondsAfterFinished != nil) {
		return nil
	}
	before := job.DeepCopy()
	if action == discardSupersededSnapshot {
		job.Spec.TTLSecondsAfterFinished = ptr.To(int32(0))
	} else if !expire {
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
