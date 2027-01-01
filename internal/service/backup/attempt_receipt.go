package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const backupAttemptAnnotation = "kubebao.org/backup-attempt"

var errBackupReceipt = errors.New("backup attempt receipt")

// The Job carries its attempt receipt before it can execute. A new controller
// can recover the receipt if its creator stops before recording Cluster status.
type backupAttemptReceipt struct {
	Time          time.Time `json:"time"`
	ScheduledTime time.Time `json:"scheduledTime"`
	NextScheduled time.Time `json:"nextScheduled"`
	ManualTrigger string    `json:"manualTrigger,omitempty"`
}

// A legacy Job has no receipt. An empty annotation is present but invalid.
func decodeBackupAttempt(cluster *api.OpenBaoCluster, job *batchv1.Job) (*backupAttemptReceipt, error) {
	raw, present := job.Annotations[backupAttemptAnnotation]
	if !present {
		// Older operator versions did not write receipts. Keep their Jobs
		// observable without inventing an acknowledgement for a newer request.
		return nil, nil
	}
	var receipt backupAttemptReceipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, fmt.Errorf("decode %w for Job %s/%s: %w", errBackupReceipt, job.Namespace, job.Name, err)
	}
	if receipt.Time.IsZero() || receipt.ScheduledTime.IsZero() || !receipt.NextScheduled.After(receipt.ScheduledTime) ||
		job.Name != backupJobName(cluster, receipt.ScheduledTime) {
		return nil, fmt.Errorf("invalid %w for Job %s/%s", errBackupReceipt, job.Namespace, job.Name)
	}
	return &receipt, nil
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
	// Record the owned Job even if its receipt is absent or invalid. The
	// separate attempt write below rechecks that we still hold the reservation.
	if err := m.markBackupJobObserved(ctx, cluster, job.Name); err != nil {
		return nil, err
	}
	receipt, err := decodeBackupAttempt(cluster, job)
	if err != nil || receipt == nil {
		return nil, err
	}
	if !backupJobReserved(cluster, job.Name) {
		return nil, fmt.Errorf("backup attempt Job %s/%s does not match the held operation", job.Namespace, job.Name)
	}
	update, err := m.recordBackupAttempt(ctx, cluster, *receipt)
	if err != nil {
		return nil, fmt.Errorf("record backup attempt receipt for Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	// Both a successful Create and recovery after a lost response arrive here.
	// Emit events outside the retryable status callback on first confirmation.
	if update.manualAccepted {
		m.recordManualTriggerAccepted(logger, cluster, receipt.ManualTrigger)
	}
	if update.advanced {
		m.emitNormalEvent(cluster, ReasonBackupStarted, "Backup started for schedule %s",
			receipt.ScheduledTime.UTC().Format(time.RFC3339))
	}
	return receipt, nil
}

// Observed active and terminal Jobs share the same recovery rule. Creation
// handles a legacy collision separately because it still has the original request.
func (m *Manager) recoverObservedBackup(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, job *batchv1.Job,
) (*backupAttemptReceipt, error) {
	receipt, err := m.recoverBackupAttempt(ctx, logger, cluster, job)
	if err != nil || receipt != nil || job == nil {
		return receipt, err
	}

	// A legacy name proves only the persisted scheduled occurrence. It cannot
	// acknowledge a manual request.
	status := cluster.Status.Backup
	if cluster.Spec.Backup == nil || status == nil || status.NextScheduledBackup == nil {
		return nil, nil
	}
	scheduled := status.NextScheduledBackup.Time
	now := time.Now().UTC()
	if scheduled.After(now) || backupJobName(cluster, scheduled) != job.Name {
		return nil, nil
	}
	schedule, err := ParseSchedule(cluster.Spec.Backup.Schedule)
	if err != nil {
		return nil, nil // Existing Jobs still complete when a schedule edit is invalid.
	}
	next := schedule.Next(now)
	if next.IsZero() {
		return nil, nil
	}
	_, err = m.recordBackupAttempt(ctx, cluster, backupAttemptReceipt{
		Time: now, ScheduledTime: scheduled, NextScheduled: next,
	})
	return nil, err
}
