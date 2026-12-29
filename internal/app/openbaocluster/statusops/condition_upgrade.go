package statusops

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const (
	upgradeRequestRetryFieldPath   = "spec.upgrade.requests.retry"
	upgradeRequestPromoteFieldPath = "spec.upgrade.requests.promote"
)

func blueGreenInProgress(bg *openbaov1alpha1.BlueGreenStatus) bool {
	return bg != nil && bg.Phase != "" && bg.Phase != openbaov1alpha1.PhaseIdle
}

// The recorded target takes precedence over a later spec edit. Only older
// BlueGreen checkpoints can lack a target and need the requested version.
func buildUpgradingCondition(status *openbaov1alpha1.OpenBaoClusterStatus, spec *openbaov1alpha1.OpenBaoClusterSpec) metav1.Condition {
	cond := metav1.Condition{Type: string(openbaov1alpha1.ConditionUpgrading), Status: metav1.ConditionTrue, Reason: ReasonInProgress}
	rolling, bg := status.Upgrade, status.BlueGreen
	switch {
	case upgrade.UpgradeFailed(rolling):
		cond.Status = metav1.ConditionFalse
		cond.Reason = upgrade.UpgradeFailureReason(rolling)
		cond.Message = buildRollingUpgradeFailedMessage(rolling)
	case rolling != nil:
		from, to := rollingVersionRange(rolling)
		cond.Message = fmt.Sprintf("Rolling upgrade from %s to %s is in progress (partition=%d).", from, to, rolling.CurrentPartition)
	case blueGreenInProgress(bg):
		from, to := blueGreenVersionRange(status, spec.Version)
		cond.Message = buildBlueGreenUpgradeMessage(bg, from, to, status.BreakGlass, manualApprovalRequired(bg, status.Operations))
	case upgrade.RolledBackTarget(spec, status):
		cond.Status = metav1.ConditionFalse
		cond.Reason = reasonUpgradeRolledBack
		cond.Message = fmt.Sprintf("Blue-green upgrade to %s rolled back. Fix the cause, then set %s to a new value to retry.", spec.Version, upgradeRequestRetryFieldPath)
	default:
		cond.Status = metav1.ConditionFalse
		cond.Reason = reasonIdle
		cond.Message = "No upgrade is currently in progress"
	}
	return cond
}

func buildBreakGlassConditionMessage(detail string) string {
	message := ensureSentence(fallbackLabel(detail, "Break glass mode is active."))
	return message + " Next step: follow status.breakGlass.steps and set spec.breakGlassAck to status.breakGlass.nonce when it is safe to resume automation."
}

func buildRollingUpgradeFailedMessage(progress *openbaov1alpha1.UpgradeProgress) string {
	from, to := rollingVersionRange(progress)
	detail := ensureSentence(fallbackLabel(upgrade.UpgradeFailureMessage(progress), "The operator recorded a failure."))
	return fmt.Sprintf(
		"Rolling upgrade from %s to %s is paused. %s Next step: set %s to a new non-empty value on this OpenBaoCluster to retry.",
		from,
		to,
		detail,
		upgradeRequestRetryFieldPath,
	)
}

func buildBlueGreenUpgradeMessage(
	status *openbaov1alpha1.BlueGreenStatus,
	from, to string,
	hold *openbaov1alpha1.BreakGlassStatus,
	awaitingApproval bool,
) string {
	if hold != nil && hold.Active {
		return fmt.Sprintf(
			"Blue/green upgrade from %s to %s is paused in break glass mode. %s",
			from, to, buildBreakGlassConditionMessage(hold.Message))
	}
	greenRevision := fallbackLabel(status.GreenRevision, "pending")
	blueRevision := fallbackLabel(status.BlueRevision, "current")

	switch status.Phase {
	case openbaov1alpha1.PhaseDeployingGreen:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is deploying Green revision %s.", from, to, greenRevision)
	case openbaov1alpha1.PhaseJoiningMesh:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is joining Green revision %s to the Raft mesh.", from, to, greenRevision)
	case openbaov1alpha1.PhaseSyncing:
		if awaitingApproval {
			return fmt.Sprintf(
				"Blue/green upgrade from %s to %s has synchronized Green revision %s. To approve promotion, set %s to a new non-empty value.",
				from,
				to,
				greenRevision,
				upgradeRequestPromoteFieldPath,
			)
		}
		return fmt.Sprintf("Blue/green upgrade from %s to %s is verifying Green revision %s before promotion.", from, to, greenRevision)
	case openbaov1alpha1.PhasePromoting:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is promoting Green revision %s.", from, to, greenRevision)
	case openbaov1alpha1.PhaseDemotingBlue:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is demoting Blue revision %s after promoting Green revision %s.", from, to, blueRevision, greenRevision)
	case openbaov1alpha1.PhaseCleanup:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is cleaning up Blue revision %s after promoting Green revision %s.", from, to, blueRevision, greenRevision)
	case openbaov1alpha1.PhaseRestoringReadReplicas:
		if status.RollbackStartTime != nil {
			return "Blue/green rollback is restoring steady read replicas before marking the rollback complete."
		}
		return "Blue/green upgrade is restoring steady read replicas before marking the rollout complete."
	case openbaov1alpha1.PhaseRollingBack:
		return fmt.Sprintf(
			"Blue/green upgrade from %s to %s is rolling back to Blue revision %s. %s",
			from,
			to,
			blueRevision,
			rollbackReasonSentence(status.RollbackReason),
		)
	case openbaov1alpha1.PhaseRollbackCleanup:
		return fmt.Sprintf(
			"Blue/green upgrade from %s to %s is finalizing rollback to Blue revision %s. %s",
			from,
			to,
			blueRevision,
			rollbackReasonSentence(status.RollbackReason),
		)
	case openbaov1alpha1.PhaseIdle:
		return "No upgrade is currently in progress"
	default:
		return fmt.Sprintf("Blue/green upgrade from %s to %s is in phase %s.", from, to, status.Phase)
	}
}

func rollingVersionRange(progress *openbaov1alpha1.UpgradeProgress) (string, string) {
	return fallbackLabel(progress.FromVersion, "unknown"), fallbackLabel(progress.TargetVersion, "unknown")
}

func blueGreenVersionRange(status *openbaov1alpha1.OpenBaoClusterStatus, target string) (string, string) {
	if bg := status.BlueGreen; bg != nil && bg.GreenVersion != "" {
		target = bg.GreenVersion
	}
	return fallbackLabel(status.CurrentVersion, "unknown"), fallbackLabel(target, "unknown")
}

func manualApprovalRequired(bg *openbaov1alpha1.BlueGreenStatus, ops *openbaov1alpha1.ClusterOperationsStatus) bool {
	if !bg.ManualPromotionRequired || ops == nil || ops.Upgrade == nil || ops.Upgrade.Active == nil {
		return false
	}
	active := ops.Upgrade.Active
	return active.Strategy == openbaov1alpha1.UpdateStrategyBlueGreen &&
		active.ExecutionID != "" && active.ExecutionID == bg.OperationID &&
		active.Stage == openbaov1alpha1.UpgradeStageAwaitingPromotion
}

func rollbackReasonSentence(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "Rollback is active."
	}
	return ensureSentence("Rollback reason: " + reason)
}

func fallbackLabel(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func ensureSentence(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return ""
	}
	switch {
	case strings.HasSuffix(message, "."),
		strings.HasSuffix(message, "!"),
		strings.HasSuffix(message, "?"):
		return message
	default:
		return message + "."
	}
}
