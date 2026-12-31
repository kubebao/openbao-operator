package restore

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const (
	ReasonRecoveryAwaitingAcknowledgement = "AwaitingAcknowledgement"
	ReasonRecoveryBlocked                 = "RecoveryBlocked"
	ReasonRecoveryWaitingForPod           = "WaitingForPod"
	ReasonRecoveryHealthUnavailable       = "VoterHealthUnavailable"
	ReasonRecoveryAccessUnavailable       = "OperatorAccessUnavailable"
	ReasonRecoveryMembershipChanged       = "MembershipChanged"
	ReasonRecoveryRestarting              = "Restarting"
	ReasonRecoveryResumed                 = "Resumed"
	ReasonRecoveryAbandoned               = "Abandoned"
)

// recoveryIssue carries an operator-defined diagnostic. Provider responses stay
// in the error chain and are never copied into request status.
type recoveryIssue struct {
	reason  string
	message string
	cause   error
}

func (e *recoveryIssue) Error() string { return e.message }
func (e *recoveryIssue) Unwrap() error { return e.cause }

// recoveryBlocked keeps the regular poll for a known recovery precondition.
func recoveryBlocked(format string, args ...any) error {
	return &recoveryIssue{reason: ReasonRecoveryBlocked, message: fmt.Sprintf(format, args...)}
}

// A stale request requires another observation. Only Resume reports an
// unexpected provider failure in status, without exposing its response.
func (m *Manager) reportRecovery(ctx context.Context, request *api.OpenBaoRestore,
	action api.RestoreAdministratorDisposition, err error,
) (ctrl.Result, error) {
	if errors.Is(err, errRestoreObservationChanged) {
		return ctrl.Result{}, err
	}
	poll := ctrl.Result{RequeueAfter: restoreRequeueJobCheck}
	var issue *recoveryIssue
	if !errors.As(err, &issue) {
		if action != api.RestoreAdministratorResume {
			return poll, err
		}
		issue = &recoveryIssue{reason: ReasonRecoveryBlocked, cause: err,
			message: "Resume is waiting for recovery prerequisites; inspect the controller error and repair the target, or use Abandon for administrator recovery"}
	}

	reason, message := issue.reason, issue.message
	current := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
	if request.Status.Message == message && current != nil && current.Status == metav1.ConditionFalse &&
		current.Reason == reason && current.Message == message && current.ObservedGeneration == request.Generation {
		return poll, issue.cause
	}

	before := request.DeepCopy()
	request.Status.Message = message
	meta.SetStatusCondition(&request.Status.Conditions, metav1.Condition{
		Type: constants.RestoreRecoveryReleasedConditionType, Status: metav1.ConditionFalse,
		Reason: reason, Message: message, ObservedGeneration: request.Generation,
	})
	return poll, errors.Join(issue.cause, m.patchStatus(ctx, request, before))
}
