package backup

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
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
func (m *Manager) markBackupSubmission(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	reader := retentionGuardReader{
		Reader: m.reader, uid: cluster.UID, lockMessage: backupJobLockMessage(name), submitting: true,
	}
	return opslifecycle.AcquireWithReader(ctx, reader, m.client, cluster, backupOperationLock,
		opslifecycle.AcquireOptions{Message: backupSubmissionMessage(name)})
}

// An owned, observed Job resolves submission uncertainty. The reader guards the
// previous message so another backup operation cannot be rebound by this write.
func (m *Manager) observeBackupSubmission(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	switch heldBackupReservation(cluster.Status.OperationLock).phaseFor(name) {
	case backupReserved:
		return nil
	case backupSubmitting:
		return opslifecycle.AcquireWithReader(ctx,
			retentionGuardReader{Reader: m.reader, uid: cluster.UID, lockMessage: backupSubmissionMessage(name)},
			m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{Message: backupJobLockMessage(name)})
	default:
		return fmt.Errorf("backup Job %s/%s does not match the held operation", cluster.Namespace, name)
	}
}
