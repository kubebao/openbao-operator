package restore

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

var errRestoreTargetDeleting = errors.New("restore target is being deleted")

// readLockedTarget checks the profile and authentication used for readiness
// and the Job. The hold patch uses this object's resource version.
func (m *Manager) readLockedTarget(
	ctx context.Context, request *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	live := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return nil, err
	}

	if live.UID != cluster.UID || !restoreOperationLock(request).IsHeldBy(live.Status.OperationLock) {
		return nil, fmt.Errorf("restore requires the original locked target")
	}
	if live.DeletionTimestamp != nil {
		return nil, errRestoreTargetDeleting
	}
	if live.Spec.Profile != cluster.Spec.Profile {
		return nil, fmt.Errorf("restore target profile changed during preparation")
	}
	if effectiveRestoreJWTRole(request, live) != effectiveRestoreJWTRole(request, cluster) {
		return nil, fmt.Errorf("restore target authentication changed during preparation")
	}
	if restoreExecutorMode(request, cluster) == constants.ExecutorModeRestoreReadOnlySource &&
		restoreExecutorOverride(request, live) != restoreExecutorOverride(request, cluster) {
		return nil, fmt.Errorf("restore target backup image changed during preparation")
	}
	return live, nil
}

func (m *Manager) holdTarget(
	ctx context.Context, request *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	live, err := m.readLockedTarget(ctx, request, cluster)
	if err != nil {
		return err
	}
	if err := verifyRestoreHandoff(live); err != nil {
		return err
	}
	if request.Spec.ClusterTemplate == nil && restorePools(cluster) != restorePools(live) {
		return fmt.Errorf("restore target pools changed while building the Job")
	}
	if err := m.checkRequest(ctx, request); err != nil {
		return err
	}

	marker := restoreExecutionOperationID(request)
	if value := live.Annotations[constants.AnnotationRestoreHold]; value != "" {
		if value != marker {
			return fmt.Errorf("target belongs to another held restore")
		}
		return nil
	}

	before := live.DeepCopy()
	if live.Annotations == nil {
		live.Annotations = make(map[string]string)
	}

	live.Annotations[constants.AnnotationRestoreHold] = marker
	return m.client.Patch(ctx, live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// PendingRecoveryAction interprets the acknowledgement for the specified operation.
// A persisted restart continues after annotation removal. Only a matching
// Abandon can stop it before release. A recorded disposition ends both actions.
func PendingRecoveryAction(request *openbaov1alpha1.OpenBaoRestore, operationID string) openbaov1alpha1.RestoreAdministratorDisposition {
	if request.Status.AdministratorDisposition != "" {
		return ""
	}
	ack := request.Annotations[constants.AnnotationRestoreAcknowledge]
	if ack == operationID+"/Abandon" {
		return openbaov1alpha1.RestoreAdministratorAbandon
	}
	if request.Status.Restart != nil || ack == operationID+"/Resume" {
		return openbaov1alpha1.RestoreAdministratorResume
	}
	return ""
}

func (m *Manager) reconcileAcknowledgement(
	ctx context.Context, logger logr.Logger,
	request *openbaov1alpha1.OpenBaoRestore,
) (ctrl.Result, error) {
	cleanupFailed := request.Status.Target != nil && request.Status.Target.Cleanup == openbaov1alpha1.RestoreTargetCleanupFailed
	if request.Status.Phase != openbaov1alpha1.RestorePhaseUnknown && !cleanupFailed {
		return ctrl.Result{}, nil
	}

	if action := PendingRecoveryAction(request, restoreExecutionOperationID(request)); action != "" {
		if cleanupFailed && action == openbaov1alpha1.RestoreAdministratorResume {
			return m.blockAcknowledgement(ctx, request, "Target cleanup failed; use Abandon after administrator cleanup")
		}
		if request.Spec.TargetLifecycle == openbaov1alpha1.RestoreTargetLifecycleDisposable && action == openbaov1alpha1.RestoreAdministratorResume {
			return m.blockAcknowledgement(ctx, request, "Disposable targets cannot resume; use Abandon after administrator cleanup")
		}

		blocked, err := m.releaseAcknowledgedTarget(ctx, request, action)
		if err != nil {
			if errors.Is(err, errRestoreObservationChanged) {
				return ctrl.Result{}, err
			}
			if action == openbaov1alpha1.RestoreAdministratorResume {
				var issue *recoveryIssue
				if errors.As(err, &issue) {
					result, patchErr := m.reportRecovery(ctx, request, issue.reason, issue.message)
					return result, errors.Join(issue.cause, patchErr)
				}
				result, patchErr := m.blockAcknowledgement(ctx, request,
					"Resume is waiting for recovery prerequisites; inspect the controller error and repair the target, or use Abandon for administrator recovery")
				return result, errors.Join(err, patchErr)
			}
			return ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, err
		}
		if blocked != "" {
			return m.blockAcknowledgement(ctx, request, blocked)
		}

		if err := m.recordDisposition(ctx, request, action, cleanupFailed); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("Administrator released restore management hold", "restore_name", request.Name, "disposition", action)
	}

	// A crash can separate the disposition and completion writes. The durable
	// receipt survives removal of the acknowledgement that authorized release.
	if retainedTargetAccepted(request) {
		return ctrl.Result{}, m.completeRestore(ctx, logger, request, "Fresh target application confirmed; administrator accepted the retained target")
	}

	return ctrl.Result{}, nil
}

func (m *Manager) recordDisposition(ctx context.Context, request *openbaov1alpha1.OpenBaoRestore,
	action openbaov1alpha1.RestoreAdministratorDisposition, cleanupFailed bool,
) error {
	// This records administrator responsibility, never proof of snapshot application.
	before := request.DeepCopy()
	request.Status.AdministratorDisposition = action
	reason := ReasonRecoveryResumed
	if action == openbaov1alpha1.RestoreAdministratorResume {
		request.Status.Message = "Administrator accepted recovery; voter and read-replica restarts completed and management resumed. Snapshot application remains unconfirmed for existing targets"
	} else {
		reason = ReasonRecoveryAbandoned
		request.Status.Message = "Administrator abandoned operator recovery; the original target is left paused if present"
	}
	if cleanupFailed {
		request.Status.Phase = openbaov1alpha1.RestorePhaseFailed
	}
	now := metav1.Now()
	request.Status.CompletionTime = &now
	meta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{Type: constants.RestoreRecoveryReleasedConditionType, Status: metav1.ConditionTrue,
		Reason: reason, Message: "Administrator accepted responsibility for remaining processes and resources; this is not application or deletion proof.",
		ObservedGeneration: request.Generation})
	return m.patchStatus(ctx, request, before)
}

func (m *Manager) blockAcknowledgement(ctx context.Context, request *openbaov1alpha1.OpenBaoRestore, message string) (ctrl.Result, error) {
	return m.reportRecovery(ctx, request, ReasonRecoveryBlocked, message)
}

// Abandon can release a request after its target was replaced. It never changes
// the replacement. The administrator assumes responsibility for remaining resources.
func (m *Manager) releaseAcknowledgedTarget(ctx context.Context, request *openbaov1alpha1.OpenBaoRestore, action openbaov1alpha1.RestoreAdministratorDisposition) (string, error) {
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			if action == openbaov1alpha1.RestoreAdministratorAbandon {
				return "", nil
			}
			return "Target is absent; use Abandon after administrator recovery", nil
		}
		return "", err
	}

	targetUID := cluster.UID
	if request.Status.Execution != nil && request.Status.Execution.TargetUID != "" {
		targetUID = request.Status.Execution.TargetUID
	} else if request.Status.Target != nil {
		targetUID = request.Status.Target.UID
	}
	if cluster.UID != targetUID {
		if action == openbaov1alpha1.RestoreAdministratorAbandon {
			return "", nil
		}
		return "Target UID differs; use Abandon after administrator recovery; the replacement will not be changed", nil
	}

	// A lock written by 0.7.1 identifies only a name. Keep the hold in
	// place until a compatible controller has resolved that reservation.
	expected := restoreOperationLock(request)
	if held := cluster.Status.OperationLock; held != nil && !expected.IsHeldBy(held) {
		if held.Operation == expected.Operation && held.Holder == expected.Holder && held.RequestUID == "" {
			return "Cannot verify ownership of the target lock. Finish recovery with the previous operator before upgrading", nil
		}
		return "Target is locked by another operation. Wait for it to finish before retrying", nil
	}
	if action == openbaov1alpha1.RestoreAdministratorResume {
		if blocked, err := m.resumeAcknowledgedTarget(ctx, request, cluster); blocked != "" || err != nil {
			return blocked, err
		}
	}

	var releaseErr error
	if cluster.Annotations[constants.AnnotationRestoreHold] == restoreExecutionOperationID(request) ||
		(action == openbaov1alpha1.RestoreAdministratorAbandon && cluster.Annotations[constants.AnnotationRestoreHold] == "" &&
			(cluster.Annotations[constants.AnnotationRestoreOrigin] == string(request.UID) || request.Status.Restart != nil)) {
		if err := m.checkRequest(ctx, request); err != nil {
			return "", err
		}
		before := cluster.DeepCopy()
		if action == openbaov1alpha1.RestoreAdministratorAbandon {
			cluster.Spec.Paused = true
		}
		delete(cluster.Annotations, constants.AnnotationRestoreHold)
		if request.Status.Target != nil && cluster.Annotations[constants.AnnotationRestoreOrigin] == string(request.UID) {
			delete(cluster.Annotations, constants.AnnotationRestoreOrigin)
		}
		if err := m.client.Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return "", err
		}
		releaseErr = m.finishHoldRelease(ctx, request, cluster)
	} else {
		releaseErr = m.releaseRestoreLock(ctx, request, cluster)
	}
	if opslifecycle.IsLockHeld(releaseErr) {
		return "Target lock changed during recovery. Verify ownership before retrying", nil
	}
	return "", releaseErr
}

func (m *Manager) resumeAcknowledgedTarget(ctx context.Context, request *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	if err := verifyRestoreHandoff(cluster); err != nil {
		return err.Error() + "; use Abandon for administrator recovery", nil
	}
	if cluster.Spec.Paused || cluster.DeletionTimestamp != nil {
		return "Target is paused or deleting. Use Abandon for administrator recovery", nil
	}
	execution := request.Status.Execution
	if execution == nil || execution.JobUID == "" {
		return "Executor identity is unbound; use Abandon for administrator recovery", nil
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: request.Namespace, Name: execution.JobName, UID: execution.JobUID}}
	pending, err := m.restoreExecutorPending(ctx, job)
	if err != nil {
		return "", err
	}
	if pending != "" {
		return "", &recoveryIssue{reason: ReasonRecoveryBlocked, message: pending}
	}
	done, err := m.restartAcknowledgedTarget(ctx, request, cluster)
	if err != nil {
		return "", err
	}
	if !done {
		return "", &recoveryIssue{reason: ReasonRecoveryRestarting,
			message: "Managed restart intent is recorded; the hold remains until all Pod replacements are ready"}
	}
	if hold := cluster.Annotations[constants.AnnotationRestoreHold]; hold != "" && hold != restoreExecutionOperationID(request) {
		return "Target has another restore hold; use Abandon for administrator recovery", nil
	}

	return "", nil
}
