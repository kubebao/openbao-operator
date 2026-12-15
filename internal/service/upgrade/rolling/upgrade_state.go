package rolling

import (
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

type upgradeAction string

const (
	upgradeIdle         upgradeAction = "idle"
	upgradeStart        upgradeAction = "start"
	upgradeResume       upgradeAction = "resume"
	upgradeRetry        upgradeAction = "retry"
	upgradeRetarget     upgradeAction = "retarget"
	upgradeWaitForRetry upgradeAction = "wait-for-retry"
)

type upgradeDecision struct {
	action           upgradeAction
	retryRequest     string
	acknowledgements upgrade.RequestAcknowledgements
}

// decideUpgrade selects work from the observed state without changing it.
// A retry that authorizes work is acknowledged with the checkpoint. AdminOps
// acknowledges ignored requests even when reconciliation returns an error.
func decideUpgrade(cluster *openbaov1alpha1.OpenBaoCluster) upgradeDecision {
	progress := cluster.Status.Upgrade
	retryPending := upgrade.RetryRequestPending(cluster)
	decision := upgradeDecision{}
	switch {
	case progress == nil:
		decision.action = upgradeIdle
		if cluster.Status.CurrentVersion != "" && !semver.SameVersion(cluster.Spec.Version, cluster.Status.CurrentVersion) {
			decision.action = upgradeStart
		}
	case cluster.Spec.Version != progress.TargetVersion:
		decision.action = upgradeRetarget
		decision.retryRequest = legacyCleanupRetry(cluster)
	case !upgrade.UpgradeFailed(progress):
		decision.action = upgradeResume
	case retryPending:
		decision.action = upgradeRetry
		decision.retryRequest = upgrade.RetryRequestValue(cluster)
	default:
		decision.action = upgradeWaitForRetry
	}
	if retryPending && decision.retryRequest == "" {
		decision.acknowledgements.Retry = upgrade.RetryRequestValue(cluster)
	}
	return decision
}

// Only an unhandled request can authorize cleanup without a reliable start time.
func legacyCleanupRetry(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if progress := cluster.Status.Upgrade; progress != nil && progress.ExecutionID == "" && upgrade.RetryRequestPending(cluster) {
		return upgrade.RetryRequestValue(cluster)
	}
	return ""
}
