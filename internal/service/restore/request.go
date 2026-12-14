package restore

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

var errRestoreObservationChanged = errors.New("restore observation changed during reconciliation")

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

func canOverrideRestoreLock(request *api.OpenBaoRestore, current *api.OperationLockStatus) bool {
	return request.Spec.OverrideOperationLock && request.Spec.Force &&
		current != nil && current.Operation != api.ClusterOperationRestore
}

// A fresh target is bound before validation. An existing target is selected
// by name until the execution records its UID.
func restoreLockTargetMatches(request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) bool {
	if execution := request.Status.Execution; execution != nil && execution.TargetUID != "" {
		return execution.TargetUID == cluster.UID
	}
	if request.Spec.ClusterTemplate != nil {
		return request.Status.Target != nil && request.Status.Target.UID == cluster.UID
	}
	return true
}

func (m *Manager) acquireRestoreLock(
	ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster,
	forceIf func(*api.OperationLockStatus) bool,
) (opslifecycle.AcquireResult, error) {
	if !restoreLockTargetMatches(request, cluster) {
		return opslifecycle.AcquireResult{}, errRestoreObservationChanged
	}
	lock := restoreOperationLock(request)
	var acquiring bool
	result, err := opslifecycle.AcquireWithReaderResult(ctx, m.reader, m.client, cluster, lock, opslifecycle.AcquireOptions{
		Message: restoreLockMessage(request),
		ForceIf: forceIf,
		Check: func(live *api.OpenBaoCluster) error {
			acquiring = false
			if err := m.checkRequest(ctx, request); err != nil {
				return err
			}
			acquiring = !lock.IsHeldBy(live.Status.OperationLock)
			return nil
		},
	})
	if !acquiring || opslifecycle.IsLockHeld(err) {
		return result, err
	}
	if ctx.Err() != nil {
		return result, errors.Join(err, ctx.Err())
	}

	// An older controller may have finalized a cancellation without changing
	// the target version. Compensate for an observed late write in that case.
	checkErr := retryRestoreLockCleanup(ctx, func() error {
		return m.confirmRestoreLock(ctx, request, cluster)
	})
	if checkErr != nil {
		return result, checkErr
	}
	return result, err
}

func retryRestoreLockCleanup(ctx context.Context, cleanup func() error) error {
	retryable := func(err error) bool {
		return ctx.Err() == nil && (operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsTransientConnection(err))
	}
	return retry.OnError(retry.DefaultRetry, retryable, cleanup)
}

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

// Every acquisition reads the cluster before it checks the request. Once
// deletion starts, advancing the cluster version invalidates all outstanding
// acquisitions. An empty lock alone does not exclude an unanswered write.
func (m *Manager) invalidateRestoreAcquisition(ctx context.Context, request *api.OpenBaoRestore, cluster *api.OpenBaoCluster) error {
	if request.DeletionTimestamp == nil || !restoreSubmissionExcluded(request) ||
		request.Status.Phase == "" || request.Status.Phase == api.RestorePhasePending {
		return nil
	}

	// Only clean up a label for this request, including after a lost response.
	key := constants.LabelOpenBaoRestoreCancellationPrefix + string(request.UID)
	_, marked := cluster.Labels[key]
	held := cluster.Status.OperationLock
	// Releasing our own lock changes the version. A different holder
	// already excludes a pending acquisition unless takeover is possible.
	if !marked && held != nil && !canOverrideRestoreLock(request, held) {
		return nil
	}

	// A no-op patch need not advance the resource version. Use a temporary
	// label so cancellation also works at the annotation size limit.
	// Removing a label left by this request also advances the version.
	for range 2 {
		if err := m.checkRequest(ctx, request); err != nil {
			return err
		}
		before := cluster.DeepCopy()
		if _, ok := cluster.Labels[key]; ok {
			delete(cluster.Labels, key)
		} else {
			if cluster.Labels == nil {
				cluster.Labels = make(map[string]string)
			}
			cluster.Labels[key] = "true"
		}
		if err := m.client.Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("invalidate outstanding restore lock write: %w", err)
		}
		if cluster.ResourceVersion == before.ResourceVersion {
			return errRestoreObservationChanged
		}
		if _, ok := cluster.Labels[key]; !ok {
			return nil
		}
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
