package backup

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

// patchStatusSSA updates the backup status using Server-Side Apply.
func (m *Manager) patchStatusSSA(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}

	uid := cluster.UID
	return m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != uid {
			return fmt.Errorf("cluster identity changed while updating backup status")
		}
		// RestoreTest has a separate compare-and-set writer. Ordinary backup
		// observations must preserve a reservation made by another reconcile.
		currentBackup := obj.Status.Backup
		obj.Status.Backup = cluster.Status.Backup.DeepCopy()
		if currentBackup != nil && obj.Status.Backup != nil {
			obj.Status.Backup.RestoreTest = currentBackup.RestoreTest.DeepCopy()
			obj.Status.Backup.Retention = currentBackup.Retention.DeepCopy()
		}
		return nil
	}, adminops.ForceOwnershipOnConflict)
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
		if !backupOperationLock.IsHeldBy(obj.Status.OperationLock) ||
			obj.Status.OperationLock.Message != backupJobLockMessage(jobName) {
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
