package restore

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

var (
	errRestoreObservationChanged = errors.New("restore observation changed during reconciliation")
	errRestoreLockPending        = errors.New("restore lock write may still be in flight")
)

func (m *Manager) readRequest(ctx context.Context, request *api.OpenBaoRestore) (*api.OpenBaoRestore, error) {
	current := &api.OpenBaoRestore{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(request), current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read current restore request: %w", err)
	}
	return current, nil
}

// The lock holder names the request. A replacement can have the same name, so
// check the request after reading the target on every optimistic patch attempt.
func (m *Manager) checkRequest(ctx context.Context, request *api.OpenBaoRestore) error {
	current, err := m.readRequest(ctx, request)
	if err != nil {
		return err
	}
	if current == nil || current.UID != request.UID || current.ResourceVersion != request.ResourceVersion {
		return errRestoreObservationChanged
	}
	return nil
}

func (m *Manager) acquireRestoreLock(
	ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster,
	forceIf func(*api.OperationLockStatus) bool,
) (opslifecycle.AcquireResult, error) {
	lock := restoreOperationLock(request)
	var acquisitionVersion string
	result, err := opslifecycle.AcquireWithReaderResult(ctx, m.reader, m.client, cluster, lock, opslifecycle.AcquireOptions{
		Message: restoreLockMessage(request),
		ForceIf: forceIf,
		Check: func(live *api.OpenBaoCluster) error {
			acquisitionVersion = ""
			if err := m.checkRequest(ctx, request); err != nil {
				return err
			}
			if !lock.IsHeldBy(live.Status.OperationLock) {
				acquisitionVersion = live.ResourceVersion
			}
			return nil
		},
	})
	if acquisitionVersion == "" || opslifecycle.IsLockHeld(err) {
		return result, err
	}

	// A lost response can hide an accepted patch. If the request disappeared,
	// there may be no later pass. Retry only confirmation and cleanup.
	var status apierrors.APIStatus
	if err != nil && (!errors.As(err, &status) || status.Status().Code >= 500) {
		if waitErr := m.waitForRestoreLockWrite(ctx, cluster, acquisitionVersion); waitErr != nil {
			if errors.Is(waitErr, errRestoreObservationChanged) {
				return result, waitErr
			}
			return result, errors.Join(err, errRestoreLockPending, waitErr)
		}
	}
	checkErr := retryRestoreLockCleanup(ctx, func() error {
		return m.confirmRestoreLock(ctx, request, cluster)
	})
	if checkErr != nil {
		return result, checkErr
	}
	return result, err
}

// An unanswered patch can still land while the target version is unchanged.
// Allow up to ten seconds for the write to settle, with two reads per second.
// Keep the shorter conflict retries for cleanup once the write is settled.
func (m *Manager) waitForRestoreLockWrite(ctx context.Context, cluster *api.OpenBaoCluster, version string) error {
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		target := &api.OpenBaoCluster{}
		err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), target)
		if apierrors.IsNotFound(err) || (err == nil && target.UID != cluster.UID) {
			return false, errRestoreObservationChanged
		}
		if err != nil {
			if operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsTransientConnection(err) {
				return false, nil
			}
			return false, fmt.Errorf("check pending restore lock write: %w", err)
		}
		return target.ResourceVersion != version, nil
	})
}

func retryRestoreLockCleanup(ctx context.Context, cleanup func() error) error {
	retryable := func(err error) bool {
		return ctx.Err() == nil && (operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsTransientConnection(err))
	}
	return retry.OnError(retry.DefaultRetry, retryable, cleanup)
}

// Cancellation can finish while the first lock patch is in flight. If there
// was no lock to release, the target resource version need not have changed.
func (m *Manager) confirmRestoreLock(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	current, err := m.readRequest(ctx, request)
	if err != nil {
		return err
	}
	if current != nil && current.UID == request.UID {
		if current.ResourceVersion == request.ResourceVersion {
			return nil
		}
		if current.DeletionTimestamp == nil || !restoreSubmissionExcluded(current) {
			return errRestoreObservationChanged
		}
	}
	// Never undo a successor's renewal, even if the holder and timestamps
	// match. Older locks without a request UID also stay untouched here.
	check := func(live *api.OpenBaoCluster) error {
		if live.Status.OperationLock.Message != restoreLockMessage(request) {
			return errRestoreObservationChanged
		}
		return nil
	}
	err = opslifecycle.ReleaseWithReaderIf(ctx, m.reader, m.client, cluster, restoreOperationLock(request), check)
	if err != nil && !opslifecycle.IsLockHeld(err) {
		return err
	}
	return errRestoreObservationChanged
}

func (m *Manager) releaseRestoreLock(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	check := func(live *api.OpenBaoCluster) error {
		// A concurrent preparation can install the hold between cancellation's
		// target read and lock release. Clear it before dropping the finalizer.
		if unsubmittedRestoreHold(request, live) {
			return errRestoreObservationChanged
		}
		return m.checkRequest(ctx, request)
	}
	return opslifecycle.ReleaseWithReaderIf(ctx, m.reader, m.client, cluster, restoreOperationLock(request), check)
}

// Once the target patch clears the hold, withdrawing the acknowledgement
// cannot undo it. Finish the unlock for that UID. The disposition patch
// still requires the request version that authorized the target change.
func (m *Manager) finishHoldRelease(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	check := func(live *api.OpenBaoCluster) error {
		current, err := m.readRequest(ctx, request)
		if err != nil {
			return err
		}
		if current == nil || current.UID != request.UID || live.Annotations[constants.AnnotationRestoreHold] != "" {
			return errRestoreObservationChanged
		}
		return nil
	}
	return retryRestoreLockCleanup(ctx, func() error {
		return opslifecycle.ReleaseWithReaderIf(ctx, m.reader, m.client, cluster, restoreOperationLock(request), check)
	})
}

func unsubmittedRestoreHold(request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) bool {
	return restoreSubmissionExcluded(request) &&
		cluster.Annotations[constants.AnnotationRestoreHold] == restoreExecutionOperationID(request)
}
