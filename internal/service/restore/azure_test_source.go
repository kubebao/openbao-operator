package restore

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portrestore "github.com/kubebao/openbao-operator/internal/port/restore"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

// Reconcile the source before provisioning the disposable target and again
// before committing the Job. An unbound request waits for the source to
// record its UID. A replaced source fails the request.
func (m *Manager) reconcileAzureTestSource(ctx context.Context, logger logr.Logger, request *api.OpenBaoRestore) (*ctrl.Result, error) {
	if !portrestore.IsAzureRestoreTest(request) {
		return nil, nil
	}
	fail := func(message string) (*ctrl.Result, error) {
		result, err := m.failRestore(ctx, logger, request, message, "AzureRestoreTestSourceInvalid")
		return &result, err
	}
	uid := request.Annotations[constants.AnnotationRestoreTestSource]
	source, ok := portrestore.ParseAzureTestSource(request.Annotations[constants.AnnotationRestoreTestAzureSource])
	if !ok || uid == "" || request.UID == "" || request.Spec.Source.Target.Provider != constants.StorageProviderAzure ||
		request.Spec.ClusterTemplate == nil || request.Spec.TargetLifecycle != api.RestoreTargetLifecycleDisposable {
		return fail("The Azure restore test lacks valid source evidence. Schedule a new test with the updated operator.")
	}
	// The source can stay paused before it records the child UID. Bound
	// that wait without applying the bootstrap deadline to a prepared Job.
	if request.Status.Phase == api.RestorePhaseValidating {
		if message := freshTargetTimeout(request, time.Now()); message != "" {
			result, err := m.failRestore(ctx, logger, request, message, ReasonTargetBootstrapTimedOut)
			return &result, err
		}
	}
	live := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, source.Key, live); err != nil {
		if invalidAzureTestSource(err) {
			return fail("The Azure restore test source is missing or inaccessible. Check the source cluster and controller access.")
		}
		return nil, fmt.Errorf("read Azure restore test source: %w", err)
	}
	if string(live.UID) != uid || live.DeletionTimestamp != nil || live.Spec.Profile != source.Profile {
		return fail("The Azure restore test source or its profile changed. Schedule a new test.")
	}
	backup := live.Status.Backup
	if backup == nil || backup.RestoreTest == nil || backup.RestoreTest.Active == nil {
		return fail("The Azure restore test source has no active reservation. Schedule a new test.")
	}
	run := backup.RestoreTest.Active
	if run.Namespace != request.Namespace || run.Name != request.Name || run.Key != request.Spec.Source.Key ||
		(run.UID != "" && run.UID != request.UID) {
		return fail("The Azure restore test does not match the source reservation. Check the scheduled test and snapshot.")
	}
	if run.UID == "" {
		// The scheduler observes and binds the child UID after Create.
		err := m.patchRestoreConfigurationCondition(ctx, request, metav1.ConditionUnknown,
			"AwaitingSourceBinding", "Waiting for the source cluster to record this restore test UID.")
		return &ctrl.Result{RequeueAfter: restoreRequeueJobPoll}, err
	}
	if source.Profile == api.ProfileHardened && request.Status.Phase == api.RestorePhaseValidating && request.Status.Target == nil {
		return m.reconcileAzureReaderAccess(ctx, logger, request, nil)
	}
	return nil, nil
}

func invalidAzureTestSource(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsMethodNotSupported(err)
}

// Record reader failures before provisioning a test target or acquiring a
// restore lock. A repairable Secret can wait without holding the target lock.
func (m *Manager) reconcileAzureReaderAccess(ctx context.Context, logger logr.Logger,
	request *api.OpenBaoRestore, target *api.OpenBaoCluster,
) (*ctrl.Result, error) {
	ready, err := workloadidentity.EvaluateAzureStorage(ctx, m.reader, request.Namespace,
		request.Spec.Source.Target, workloadidentity.AzureTestReader(request))
	if err != nil || ready.Status == metav1.ConditionTrue {
		return nil, err
	}
	if err := m.patchRestoreConfigurationCondition(ctx, request, ready.Status, ready.Reason, ready.Message); err != nil {
		return nil, err
	}
	return m.handleAzureReaderFailure(ctx, logger, request, target, ready)
}

func (m *Manager) handleAzureReaderFailure(ctx context.Context, logger logr.Logger,
	request *api.OpenBaoRestore, target *api.OpenBaoCluster, ready workloadidentity.Readiness,
) (*ctrl.Result, error) {
	if !restoreSubmissionExcluded(request) {
		return nil, errRestoreObservationChanged
	}
	// An immutable validation error cannot be repaired by waiting. A
	// Validating request also keeps due backups from running on this target.
	if !ready.AzureSecretCanRepair {
		result, err := m.failRestore(ctx, logger, request, ready.Message)
		return &result, err
	}
	// Validation can wait without a lock. Never clear a hold from an earlier
	// attempt or reset the reservation or execution deadline while waiting.
	if target != nil && request.Status.Execution == nil && restoreLockTargetMatches(request, target) &&
		restoreOperationLock(request).IsHeldBy(target.Status.OperationLock) && !unsubmittedRestoreHold(request, target) {
		if err := m.releaseRestoreLock(ctx, request, target); err != nil && !opslifecycle.IsLockHeld(err) {
			return nil, err
		}
	}
	return &ctrl.Result{RequeueAfter: restoreRequeueJobPoll}, nil
}
