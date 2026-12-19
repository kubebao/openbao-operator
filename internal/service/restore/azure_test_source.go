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
)

func isAzureRestoreTest(request *api.OpenBaoRestore) bool {
	// Legacy admission allowed an empty source UID on ordinary restores.
	uid := request.Annotations[constants.AnnotationRestoreTestSource]
	_, source := request.Annotations[constants.AnnotationRestoreTestAzureSource]
	return source || (uid != "" && request.Spec.Source.Target.Provider == constants.StorageProviderAzure)
}

func restoreStorageProfile(request *api.OpenBaoRestore, target *api.OpenBaoCluster) api.Profile {
	if isAzureRestoreTest(request) {
		source, ok := portrestore.ParseAzureTestSource(request.Annotations[constants.AnnotationRestoreTestAzureSource])
		if !ok || source.Profile == api.ProfileHardened {
			return api.ProfileHardened
		}
	}
	return target.Spec.Profile
}

// Check the source before provisioning the disposable target and again before
// committing the Job. Never use a replacement cluster's profile or credentials.
func (m *Manager) validateAzureTestSource(ctx context.Context, logger logr.Logger, request *api.OpenBaoRestore) (*ctrl.Result, error) {
	if !isAzureRestoreTest(request) {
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
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
			apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsMethodNotSupported(err) {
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
	return nil, nil
}
