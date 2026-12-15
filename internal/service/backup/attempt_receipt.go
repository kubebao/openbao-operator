package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const backupAttemptAnnotation = "kubebao.org/backup-attempt"

// The Job carries its attempt receipt before it can execute. A new controller
// can recover the receipt if its creator stops before recording Cluster status.
type backupAttemptReceipt struct {
	Time          time.Time `json:"time"`
	ScheduledTime time.Time `json:"scheduledTime"`
	NextScheduled time.Time `json:"nextScheduled"`
	ManualTrigger string    `json:"manualTrigger,omitempty"`
}

func backupJobLockMessage(jobName string) string {
	return "backup job " + jobName
}

func (m *Manager) recoverBackupAttempt(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, observed *batchv1.Job,
) (*backupAttemptReceipt, error) {
	if observed == nil {
		return nil, nil
	}
	job := observed
	if observed.UID == "" {
		// The create path has only the deterministic name. Read its durable
		// receipt, including when Create returned AlreadyExists.
		var err error
		job, err = opslifecycle.ReadManagedJob(ctx, m.reader, client.ObjectKeyFromObject(observed),
			cluster, api.GroupVersion.WithKind("OpenBaoCluster"), "recover backup attempt")
		if err != nil {
			return nil, fmt.Errorf("read backup attempt Job: %w", err)
		}
	}
	// A terminal Job can be collected after the live list observation. Keep
	// that UID-bound completion evidence instead of requiring another read.
	if err := opslifecycle.RequireManagedJobOwner("recover backup attempt", job, cluster,
		api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return nil, err
	}
	if err := m.observeBackupSubmission(ctx, cluster, job.Name); err != nil {
		return nil, err
	}
	raw := job.Annotations[backupAttemptAnnotation]
	if raw == "" {
		// Older operator versions did not write receipts. Keep their Jobs
		// observable without inventing an acknowledgement for a newer request.
		return nil, nil
	}
	var receipt backupAttemptReceipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, fmt.Errorf("decode backup attempt receipt for Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	if receipt.Time.IsZero() || receipt.ScheduledTime.IsZero() || !receipt.NextScheduled.After(receipt.ScheduledTime) ||
		job.Name != backupJobName(cluster, receipt.ScheduledTime) {
		return nil, fmt.Errorf("invalid backup attempt receipt for Job %s/%s", job.Namespace, job.Name)
	}
	if !backupOperationLock.IsHeldBy(cluster.Status.OperationLock) ||
		cluster.Status.OperationLock.Message != backupJobLockMessage(job.Name) {
		return nil, fmt.Errorf("backup attempt Job %s/%s does not match the held operation", job.Namespace, job.Name)
	}
	advanced, err := m.recordBackupAttempt(ctx, cluster, receipt)
	if err != nil {
		return nil, fmt.Errorf("record backup attempt receipt for Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	// Both a successful Create and recovery after a lost response arrive here.
	// Emit events outside the retryable status callback on first confirmation.
	if advanced {
		if receipt.ManualTrigger != "" {
			m.recordManualTriggerAccepted(logger, cluster, receipt.ManualTrigger)
		}
		m.emitNormalEvent(cluster, ReasonBackupStarted, "Backup started for schedule %s",
			receipt.ScheduledTime.UTC().Format(time.RFC3339))
	}
	return &receipt, nil
}

// A legacy Job's deterministic name can prove that the persisted scheduled
// occurrence already exists. It cannot acknowledge a manual request.
func (m *Manager) recoverLegacyBackupSchedule(ctx context.Context, cluster *api.OpenBaoCluster, job *batchv1.Job) error {
	status := cluster.Status.Backup
	if cluster.Spec.Backup == nil || status == nil || status.NextScheduledBackup == nil {
		return nil
	}
	scheduled := status.NextScheduledBackup.Time
	now := time.Now().UTC()
	if scheduled.After(now) || backupJobName(cluster, scheduled) != job.Name {
		return nil
	}
	schedule, err := ParseSchedule(cluster.Spec.Backup.Schedule)
	if err != nil {
		return nil // Existing Jobs still complete when a schedule edit is invalid.
	}
	next := schedule.Next(now)
	if next.IsZero() {
		return nil
	}
	_, err = m.recordBackupAttempt(ctx, cluster, backupAttemptReceipt{
		Time: now, ScheduledTime: scheduled, NextScheduled: next,
	})
	return err
}
