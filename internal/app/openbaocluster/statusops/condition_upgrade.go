package statusops

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const upgradeRequestRetryFieldPath = "spec.upgrade.requests.retry"

// The status writer can accept preparation before the first voter moves.
// Only a running report affects current health. A terminal result is history.
func activeUpgrade(status *openbaov1alpha1.OpenBaoClusterStatus) *openbaov1alpha1.ActiveUpgrade {
	if status.Operations == nil || status.Operations.Upgrade == nil {
		return nil
	}
	return status.Operations.Upgrade.Active
}

func upgradePhase(status *openbaov1alpha1.OpenBaoClusterStatus) openbaov1alpha1.ClusterPhase {
	switch {
	case upgrade.UpgradeFailed(status.Upgrade):
		return openbaov1alpha1.ClusterPhaseFailed
	case status.Upgrade != nil || activeUpgrade(status) != nil:
		return openbaov1alpha1.ClusterPhaseUpgrading
	default:
		return ""
	}
}

// Use the accepted versions even after a later edit to spec.version.
func buildUpgradingCondition(status *openbaov1alpha1.OpenBaoClusterStatus) metav1.Condition {
	cond := metav1.Condition{Type: string(openbaov1alpha1.ConditionUpgrading), Status: metav1.ConditionTrue, Reason: ReasonInProgress}
	rolling := status.Upgrade
	active := activeUpgrade(status)
	switch {
	case upgrade.UpgradeFailed(rolling):
		cond.Status = metav1.ConditionFalse
		cond.Reason = upgrade.UpgradeFailureReason(rolling)
		cond.Message = buildRollingUpgradeFailedMessage(rolling)
	case rolling != nil:
		from, to := rollingVersionRange(rolling)
		cond.Message = fmt.Sprintf("Rolling upgrade from %s to %s is in progress (partition=%d).", from, to, rolling.CurrentPartition)
	case active != nil:
		switch active.Stage {
		case openbaov1alpha1.UpgradeStageTakingSnapshot:
			cond.Message = fmt.Sprintf("Taking a snapshot before upgrading from %s to %s.", active.FromVersion, active.TargetVersion)
		case openbaov1alpha1.UpgradeStagePreparing:
			cond.Message = fmt.Sprintf("Preparing to upgrade from %s to %s.", active.FromVersion, active.TargetVersion)
		default:
			cond.Message = fmt.Sprintf("Rolling upgrade from %s to %s is in progress.", active.FromVersion, active.TargetVersion)
		}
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

func rollingVersionRange(progress *openbaov1alpha1.UpgradeProgress) (string, string) {
	return fallbackLabel(progress.FromVersion, "unknown"), fallbackLabel(progress.TargetVersion, "unknown")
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
