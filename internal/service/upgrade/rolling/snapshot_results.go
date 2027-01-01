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
)

func (m *Manager) recordFailedPreUpgradeBackupJob(
	logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, jobName string,
) error {
	logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotFailed, map[string]string{
		"cluster_namespace": cluster.Namespace, "cluster_name": cluster.Name, "job": jobName,
	})
	m.emitWarningEvent(cluster, upgrade.ReasonPreUpgradeSnapshotFailed,
		"Pre-upgrade snapshot Job %s failed. Correct the cause before retrying.", jobName)
	return operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed,
		fmt.Errorf("pre-upgrade snapshot Job %s failed for generation %d. Correct the cause before retrying",
			jobName, cluster.Generation))
}

type snapshotJobAction int

const (
	retainJob snapshotJobAction = iota
	expireJob
	stopAndExpireJob
	stopAndRetainJob
	expireJobNow
)

func (m *Manager) patchSnapshotJobDeadlines(ctx context.Context, job *batchv1.Job, action snapshotJobAction) error {
	// The active deadline requests cancellation. The TTL controls deletion
	// after completion. A reserved Job must survive cancellation as evidence.
	stop := (action == stopAndExpireJob || action == stopAndRetainJob) && ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0) != 1
	expire := action == expireJob || action == stopAndExpireJob || action == expireJobNow
	if !stop && expire == (job.Spec.TTLSecondsAfterFinished != nil) {
		return nil
	}
	before := job.DeepCopy()
	if action == expireJobNow {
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
		return fmt.Errorf("patch deadlines for pre-upgrade snapshot Job %s: %w", job.Name, err)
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
