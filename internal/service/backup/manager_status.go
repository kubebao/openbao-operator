package backup

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

// Retention and restore tests own their reservations and results independently.
func backupProgress(status *openbaov1alpha1.BackupStatus) *openbaov1alpha1.BackupStatus {
	if status == nil {
		return nil
	}
	progress := *status
	progress.Retention, progress.RestoreTest = nil, nil
	return &progress
}

// patchBackupProgress commits a result only while the observed receipt,
// schedule and history still match on each apply attempt. A confirmed write
// can also return errBackupObservationStale when read-back sees a later update.
// Report the committed result, then stop before acting on the old observation.
func (m *Manager) patchBackupProgress(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, next *openbaov1alpha1.BackupStatus,
) (confirmed bool, err error) {
	if m.adminOpsMutator == nil {
		return false, fmt.Errorf("adminops status mutator is required")
	}

	uid := cluster.UID
	expected := backupProgress(cluster.Status.Backup)
	err = m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != uid {
			return fmt.Errorf("cluster identity changed while updating backup status")
		}
		current := obj.Status.Backup
		if !equality.Semantic.DeepEqual(backupProgress(current), expected) {
			return errBackupObservationStale
		}
		obj.Status.Backup = backupProgress(next)
		if current != nil {
			obj.Status.Backup.RestoreTest = current.RestoreTest
			obj.Status.Backup.Retention = current.Retention
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return false, err
	}
	if !equality.Semantic.DeepEqual(backupProgress(cluster.Status.Backup), backupProgress(next)) {
		return true, errBackupObservationStale
	}
	return true, nil
}

// repairBackupMeasurements returns the status read back after a repair.
// If no repair is needed or the backup status disappeared, it returns nil.
func (m *Manager) repairBackupMeasurements(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, missingDuration time.Duration,
) (*openbaov1alpha1.BackupStatus, error) {
	observed := cluster.Status.Backup
	repairSize := observed.LastBackupSize != recordedBackupSize(observed)
	if !repairSize && missingDuration <= 0 {
		return nil, nil
	}
	if m.adminOpsMutator == nil {
		return nil, fmt.Errorf("adminops status mutator is required")
	}
	uid, backupName := cluster.UID, observed.LastBackupName
	err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != uid {
			return fmt.Errorf("cluster identity changed while repairing backup measurements")
		}
		current := obj.Status.Backup
		if current == nil {
			return nil
		}
		// The duration belongs to one Job. The live report can already describe
		// a later snapshot, so always take the size from that report.
		if missingDuration > 0 && current.LastBackupName == backupName && current.LastBackupDuration == "" {
			current.LastBackupDuration = missingDuration.String()
		}
		if repairSize {
			current.LastBackupSize = recordedBackupSize(current)
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return nil, fmt.Errorf("failed to repair backup measurements in status: %w", err)
	}
	return cluster.Status.Backup, nil
}

type backupAttemptUpdate struct {
	advanced       bool
	manualAccepted bool
}

// An older receipt can acknowledge a pending request without advancing time.
// On conflict, decide again against the status that the retry updates.
func (m *Manager) recordBackupAttempt(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	attempt backupAttemptReceipt,
) (backupAttemptUpdate, error) {
	if m.adminOpsMutator == nil {
		return backupAttemptUpdate{}, fmt.Errorf("adminops status mutator is required")
	}
	uid := cluster.UID
	jobName := backupJobName(cluster, attempt.ScheduledTime)
	// metav1.Time persists whole seconds. Keep recovered receipts canonical so
	// repeated observations do not rewrite an already recorded attempt.
	nowMeta := metav1.NewTime(attempt.Time.UTC().Truncate(time.Second))
	scheduledMeta := metav1.NewTime(attempt.ScheduledTime.UTC().Truncate(time.Second))
	nextMeta := metav1.NewTime(attempt.NextScheduled.UTC().Truncate(time.Second))
	var update backupAttemptUpdate
	err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != uid {
			return fmt.Errorf("cluster identity changed while recording backup attempt")
		}
		if !backupJobReserved(obj, jobName) {
			return fmt.Errorf("backup operation changed while recording attempt for Job %s", jobName)
		}
		if obj.Status.Backup == nil {
			obj.Status.Backup = &openbaov1alpha1.BackupStatus{}
		}
		status := obj.Status.Backup
		older := status.LastAttemptTime != nil && nowMeta.Before(status.LastAttemptTime)
		recorded := status.LastAttemptTime != nil && nowMeta.Equal(status.LastAttemptTime) &&
			status.LastAttemptScheduledTime != nil && scheduledMeta.Equal(status.LastAttemptScheduledTime)
		update.advanced = !older && !recorded
		if update.advanced {
			status.LastAttemptTime = &nowMeta
			status.LastAttemptScheduledTime = &scheduledMeta
			// Advance the due occurrence, but preserve a deadline already beyond
			// it. That deadline can reflect a later attempt or a schedule edit.
			if status.NextScheduledBackup == nil || !status.NextScheduledBackup.After(scheduledMeta.Time) {
				status.NextScheduledBackup = &nextMeta
			}
		}
		// Retention can revisit a recorded Job after a sibling changed the
		// acknowledgement. Restore it without announcing a new request.
		changed := attempt.ManualTrigger != "" && status.LastHandledManualTrigger != attempt.ManualTrigger
		pending := manualTriggerToken(obj) == attempt.ManualTrigger
		update.manualAccepted = changed && (update.advanced || pending)
		if changed && (!older || pending) {
			status.LastHandledManualTrigger = attempt.ManualTrigger
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return backupAttemptUpdate{}, err
	}
	return update, nil
}
