package backup

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func (m *Manager) syncBackupMetrics(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics) error {
	if metrics == nil {
		return nil
	}

	m.syncBackupStatusMetrics(cluster, metrics)

	snapshot, err := m.collectBackupJobMetricsSnapshot(ctx, cluster, metrics)
	if err != nil {
		return err
	}
	m.applyBackupJobSnapshotToMetrics(cluster, metrics, snapshot)

	return m.backfillBackupGaugesFromLatestSuccess(ctx, cluster, metrics, snapshot.newestSucceeded)
}

type backupJobMetricsSnapshot struct {
	inProgress      bool
	newestSucceeded *batchv1.Job
	newestFailed    *batchv1.Job
}

func (m *Manager) syncBackupStatusMetrics(cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics) {
	// Reflect last known status values (best effort).
	if cluster == nil || metrics == nil || cluster.Status.Backup == nil {
		return
	}

	metrics.SetConsecutiveFailures(cluster.Status.Backup.ConsecutiveFailures)

	if cluster.Status.Backup.LastAttemptTime != nil {
		metrics.SetLastAttemptTimestamp(float64(cluster.Status.Backup.LastAttemptTime.Unix()))
	}

	if cluster.Status.Backup.LastBackupTime != nil {
		metrics.SetLastSuccessTimestamp(float64(cluster.Status.Backup.LastBackupTime.Unix()))
	}

	metrics.syncLastSize(recordedBackupSize(cluster.Status.Backup))

	metrics.syncLastDuration(cluster.Status.Backup.LastBackupDuration)
}

func (m *Manager) collectBackupJobMetricsSnapshot(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics) (backupJobMetricsSnapshot, error) {
	jobList := &batchv1.JobList{}
	labelSelector := backupJobSelector(cluster.Name, constants.BackupTypeScheduled)
	if err := m.reader.List(ctx, jobList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabelsSelector{Selector: labelSelector},
	); err != nil {
		return backupJobMetricsSnapshot{}, fmt.Errorf("failed to list backup jobs for metrics sync: %w", err)
	}

	var snapshot backupJobMetricsSnapshot
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if err := opslifecycle.RequireManagedJobOwner(
			"collect backup metrics from",
			job,
			cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
		); err != nil {
			return backupJobMetricsSnapshot{}, err
		}

		switch scheduledBackupOutcome(job) {
		case batchv1.JobComplete:
			if markBackupJobMetricsSeen(cluster.Namespace, cluster.Name, job.UID, "success") {
				metrics.IncrementSuccessTotal()
			}
			snapshot.newestSucceeded = newestBackupJob(snapshot.newestSucceeded, job)
		case batchv1.JobFailed:
			if markBackupJobMetricsSeen(cluster.Namespace, cluster.Name, job.UID, "failure") {
				metrics.IncrementFailureTotal()
			}
			snapshot.newestFailed = newestBackupJob(snapshot.newestFailed, job)
		default:
			snapshot.inProgress = true
		}
	}

	return snapshot, nil
}

// Count each Job UID and outcome once per cluster in this process.
var backupJobMetricsSeen sync.Map // key: string -> struct{}

func markBackupJobMetricsSeen(namespace, name string, jobUID types.UID, outcome string) bool {
	key := namespace + "/" + name + "/" + string(jobUID) + "/" + outcome
	_, loaded := backupJobMetricsSeen.LoadOrStore(key, struct{}{})
	return !loaded
}

func newestBackupJob(a, b *batchv1.Job) *batchv1.Job {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if backupJobTimestamp(b).After(backupJobTimestamp(a)) {
		return b
	}
	return a
}

func backupJobTimestamp(job *batchv1.Job) time.Time {
	if job == nil {
		return time.Time{}
	}
	if job.Status.CompletionTime != nil {
		return job.Status.CompletionTime.Time
	}
	return job.CreationTimestamp.Time
}

func (m *Manager) applyBackupJobSnapshotToMetrics(cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics, snapshot backupJobMetricsSnapshot) {
	if metrics == nil {
		return
	}

	metrics.SetInProgress(snapshot.inProgress)

	// Set state for dashboards (state timeline panels).
	// Priority: InProgress > most recent completed job > status-derived last known state > None.
	if snapshot.inProgress {
		metrics.SetState(3)
		return
	}

	if outcome, at, ok := latestBackupOutcome(snapshot); ok {
		if !at.IsZero() {
			metrics.SetLastAttemptTimestamp(float64(at.Unix()))
		}
		metrics.SetState(outcome)
		return
	}

	if cluster != nil && cluster.Status.Backup != nil {
		if cluster.Status.Backup.LastBackupTime != nil {
			metrics.SetState(1)
			return
		}
		if cluster.Status.Backup.ConsecutiveFailures > 0 {
			metrics.SetState(2)
			return
		}
	}

	metrics.SetState(0)
}

func latestBackupOutcome(snapshot backupJobMetricsSnapshot) (outcome float64, at time.Time, ok bool) {
	if snapshot.newestSucceeded == nil && snapshot.newestFailed == nil {
		return 0, time.Time{}, false
	}

	if snapshot.newestSucceeded != nil {
		ok = true
		outcome = 1
		at = backupJobTimestamp(snapshot.newestSucceeded)
	}
	if snapshot.newestFailed != nil {
		timestamp := backupJobTimestamp(snapshot.newestFailed)
		if !ok || timestamp.After(at) {
			ok = true
			outcome = 2
			at = timestamp
		}
	}

	return outcome, at, ok
}

// A persisted snapshot report identifies the size even if an earlier controller
// left the size of the preceding backup in status.
func recordedBackupSize(status *openbaov1alpha1.BackupStatus) int64 {
	if report := status.LatestSnapshot; report != nil && report.Size > 0 {
		return report.Size
	}
	return status.LastBackupSize
}

// Retention can hold the backup lock across restarts. Refresh only the size
// here so telemetry failures do not block cleanup or change the Job duration.
func (m *Manager) syncBackupSizeForRetention(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics) {
	status := cluster.Status.Backup
	if metrics == nil || status == nil {
		return
	}
	size := recordedBackupSize(status)
	metrics.syncLastSize(size)
	if size != status.LastBackupSize {
		if err := m.backfillBackupGaugesFromLatestSuccess(ctx, cluster, metrics, nil); err != nil {
			logger.Error(err, "Failed to repair backup size during retention")
		}
	}
}

// A prior Job can outlive its snapshot. A legacy Job can lack a receipt,
// but a present receipt must identify the same scheduled occurrence.
func matchesRecordedBackup(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	key := cluster.Status.Backup.LastBackupName
	if job == nil || key == "" || backupResultKey(job) != key {
		return false
	}
	_, err := decodeBackupAttempt(cluster, job)
	return err == nil
}

func (m *Manager) backfillBackupGaugesFromLatestSuccess(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, metrics *Metrics, newestSucceeded *batchv1.Job) error {
	if metrics == nil || cluster == nil || cluster.Status.Backup == nil {
		return nil
	}

	observed := cluster.Status.Backup
	// Size comes from the live report even if the Job cannot supply timing.
	if !matchesRecordedBackup(cluster, newestSucceeded) {
		newestSucceeded = nil
	}
	if newestSucceeded != nil && observed.LastBackupTime == nil {
		metrics.SetLastSuccessTimestamp(float64(backupJobTimestamp(newestSucceeded).Unix()))
	}

	duration, hasDuration := jobDuration(newestSucceeded)
	backfillDuration := hasDuration && observed.LastBackupDuration == ""
	backfillSize := observed.LastBackupSize != recordedBackupSize(observed)
	if !backfillDuration && !backfillSize {
		return nil
	}
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}

	uid := cluster.UID
	backupName := observed.LastBackupName
	err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != uid {
			return fmt.Errorf("cluster identity changed while backfilling backup metrics")
		}
		current := obj.Status.Backup
		if current == nil {
			return nil
		}
		if backfillDuration && current.LastBackupName == backupName && current.LastBackupDuration == "" {
			current.LastBackupDuration = duration.String()
		}
		// Copy the live report's size. An older observation might refer to a
		// different snapshot, even when the Cluster UID is unchanged.
		if backfillSize {
			current.LastBackupSize = recordedBackupSize(current)
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return fmt.Errorf("failed to patch backup status after metrics backfill: %w", err)
	}

	if cluster.Status.Backup != nil {
		metrics.syncLastSize(cluster.Status.Backup.LastBackupSize)
		if backfillDuration {
			// The read-back may contain a later success or another writer's measurement.
			metrics.syncLastDuration(cluster.Status.Backup.LastBackupDuration)
		}
	}
	return nil
}

func jobDuration(job *batchv1.Job) (time.Duration, bool) {
	if job == nil || job.Status.StartTime == nil || job.Status.CompletionTime == nil {
		return 0, false
	}
	duration := job.Status.CompletionTime.Sub(job.Status.StartTime.Time)
	if duration <= 0 {
		return 0, false
	}
	return duration, true
}
