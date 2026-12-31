package restore

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
		resume := action == openbaov1alpha1.RestoreAdministratorResume
		var err error
		switch {
		case resume && cleanupFailed:
			err = recoveryBlocked("Target cleanup failed; use Abandon after administrator cleanup")
		case resume && request.Spec.TargetLifecycle == openbaov1alpha1.RestoreTargetLifecycleDisposable:
			err = recoveryBlocked("Disposable targets cannot resume; use Abandon after administrator cleanup")
		default:
			err = m.releaseAcknowledgedTarget(ctx, request, action)
		}
		if err != nil {
			return m.reportRecovery(ctx, request, action, err)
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

// The execution's target UID takes precedence. If it is missing, use the
// fresh target record even when its UID is empty. Legacy requests without
// either binding identify an existing cluster by name.
func recoveryTargetMatches(request *openbaov1alpha1.OpenBaoRestore, uid types.UID) bool {
	if execution := request.Status.Execution; execution != nil && execution.TargetUID != "" {
		return execution.TargetUID == uid
	}
	return request.Status.Target == nil || request.Status.Target.UID == uid
}

func retainedTargetAccepted(request *openbaov1alpha1.OpenBaoRestore) bool {
	// An imported historical disposition belongs to its original request.
	execution, target := request.Status.Execution, request.Status.Target
	return request.Spec.TargetLifecycle == openbaov1alpha1.RestoreTargetLifecycleRetain &&
		request.Status.AdministratorDisposition == openbaov1alpha1.RestoreAdministratorResume &&
		execution != nil && request.UID != "" && execution.OperationID == string(request.UID) &&
		target != nil && target.UID != "" && target.AppliedAt != nil && recoveryTargetMatches(request, target.UID)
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

// Abandon can release a request after its target was replaced. It never changes
// the replacement. The administrator assumes responsibility for remaining resources.
func (m *Manager) releaseAcknowledgedTarget(ctx context.Context, request *openbaov1alpha1.OpenBaoRestore,
	action openbaov1alpha1.RestoreAdministratorDisposition,
) error {
	abandon := action == openbaov1alpha1.RestoreAdministratorAbandon
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			if abandon {
				return nil
			}
			return recoveryBlocked("Target is absent; use Abandon after administrator recovery")
		}
		return err
	}

	if !recoveryTargetMatches(request, cluster.UID) {
		if abandon {
			return nil
		}
		return recoveryBlocked("Target UID differs; use Abandon after administrator recovery; the replacement will not be changed")
	}

	// A lock written by 0.7.1 identifies only a name. Keep the hold in
	// place until a compatible controller has resolved that reservation.
	expected := restoreOperationLock(request)
	if held := cluster.Status.OperationLock; held != nil && !expected.IsHeldBy(held) {
		if held.Operation == expected.Operation && held.Holder == expected.Holder && held.RequestUID == "" {
			return recoveryBlocked("Cannot verify ownership of the target lock. Finish recovery with the previous operator before upgrading")
		}
		return recoveryBlocked("Target is locked by another operation. Wait for it to finish before retrying")
	}
	if action == openbaov1alpha1.RestoreAdministratorResume {
		done, err := m.restartAcknowledgedTarget(ctx, request, cluster)
		if err != nil {
			return err
		}
		if !done {
			return &recoveryIssue{reason: ReasonRecoveryRestarting,
				message: "Managed restart intent is recorded; the hold remains until all Pod replacements are ready"}
		}
	}

	hold := cluster.Annotations[constants.AnnotationRestoreHold]
	ownsHold := hold == restoreExecutionOperationID(request)
	if action == openbaov1alpha1.RestoreAdministratorResume && hold != "" && !ownsHold {
		return recoveryBlocked("Target has another restore hold; use Abandon for administrator recovery")
	}
	// Abandon must still pause the original after an interrupted release.
	origin := cluster.Annotations[constants.AnnotationRestoreOrigin] == string(request.UID)
	pauseUnheld := abandon && hold == "" && (origin || request.Status.Restart != nil)
	var releaseErr error
	if ownsHold || pauseUnheld {
		if err := m.checkRequest(ctx, request); err != nil {
			return err
		}
		before := cluster.DeepCopy()
		if abandon {
			cluster.Spec.Paused = true
		}
		delete(cluster.Annotations, constants.AnnotationRestoreHold)
		if request.Status.Target != nil && origin {
			delete(cluster.Annotations, constants.AnnotationRestoreOrigin)
		}
		if err := m.client.Patch(ctx, cluster, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		releaseErr = m.finishHoldRelease(ctx, request, cluster)
	} else {
		releaseErr = m.releaseRestoreLock(ctx, request, cluster)
	}
	if opslifecycle.IsLockHeld(releaseErr) {
		return recoveryBlocked("Target lock changed during recovery. Verify ownership before retrying")
	}
	return releaseErr
}
