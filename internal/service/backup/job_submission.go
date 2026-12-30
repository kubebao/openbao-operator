package backup

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

var errBackupSubmissionBlocked = errors.New("backup target is deleting, paused or held for restore")

type uncertainBackupSubmissionError struct {
	cause error
}

func (e *uncertainBackupSubmissionError) Error() string { return e.cause.Error() }
func (e *uncertainBackupSubmissionError) Unwrap() error { return e.cause }

func backupCreateError(err error) error {
	if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) || apierrors.IsTooManyRequests(err) {
		return err
	}
	return &uncertainBackupSubmissionError{cause: err}
}

func backupSubmissionUncertain(err error) bool {
	var uncertain *uncertainBackupSubmissionError
	return errors.As(err, &uncertain)
}

// markBackupSubmission changes a reservation into submission intent. The
// optimistic patch checks the target and reservation together on each retry.
func (m *Manager) markBackupSubmission(ctx context.Context, cluster *api.OpenBaoCluster, name, target string) error {
	expected := backupReservation{jobName: name, phase: backupReserved}
	return opslifecycle.AcquireWithReader(ctx, m.reader, m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{
		Message: backupSubmissionMessage(name), Backup: &api.BackupOperationState{JobName: name, Submitting: true},
		Check: func(live *api.OpenBaoCluster) error {
			if err := expected.check(live); err != nil {
				return err
			}
			if live.DeletionTimestamp != nil || live.Spec.Paused || live.Annotations[constants.AnnotationRestoreHold] != "" {
				return errBackupSubmissionBlocked
			}
			// A status change can invalidate the serving identity at the same generation.
			if live.Generation != cluster.Generation || !portworkload.ServingPoolKnown(live) || backupTargetStatefulSetName(live) != target {
				return errBackupObservationStale
			}
			return nil
		},
	})
}

// Only an owned Job can resolve uncertainty about a previous submission.
func (m *Manager) observeBackupSubmission(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	reservation := heldBackupReservation(cluster)
	switch reservation.phaseFor(name) {
	case backupReserved:
		return nil
	case backupSubmitting:
		return opslifecycle.AcquireWithReader(ctx, m.reader, m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{
			Message: backupJobLockMessage(name), Backup: &api.BackupOperationState{JobName: name}, Check: reservation.check,
		})
	default:
		return fmt.Errorf("backup Job %s/%s does not match the held operation", cluster.Namespace, name)
	}
}
