package rolling

import (
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

type upgradeAction string

const (
	upgradeIdle         upgradeAction = "idle"
	upgradeStart        upgradeAction = "start"
	upgradeResume       upgradeAction = "resume"
	upgradeRetry        upgradeAction = "retry"
	upgradeRetarget     upgradeAction = "retarget"
	upgradeHoldTarget   upgradeAction = "hold-target"
	upgradeWaitForRetry upgradeAction = "wait-for-retry"
)

type upgradeDecision struct {
	action           upgradeAction
	retryRequest     string
	acknowledgements upgrade.RequestAcknowledgements
}

// decideUpgrade selects work from the observed state without changing it.
// The checkpoint acknowledges a retry that authorized work. The workflow
// commits ignored requests even when reconciliation returns an error.
func decideUpgrade(cluster *openbaov1alpha1.OpenBaoCluster) upgradeDecision {
	progress := cluster.Status.Upgrade
	retry := upgrade.PendingRequests(cluster).Retry
	target := portworkload.RollingInputsFor(cluster).Version
	decision := upgradeDecision{}
	switch {
	case progress == nil:
		decision.action = upgradeIdle
		if cluster.Status.CurrentVersion != "" && !semver.SameVersion(target, cluster.Status.CurrentVersion) {
			decision.action = upgradeStart
		}
	case target != progress.TargetVersion && startedAttempt(progress):
		// An older checkpoint without the inputs cannot authorize a different
		// publication. A failed operation must be repaired at its own version.
		decision.action = upgradeHoldTarget
		if upgrade.UpgradeFailed(progress) {
			decision.action = upgradeWaitForRetry
		}
	case target != progress.TargetVersion:
		decision.action = upgradeRetarget
		decision.retryRequest = legacyCleanupRetry(cluster)
	case !upgrade.UpgradeFailed(progress):
		decision.action = upgradeResume
	case retry != "":
		decision.action = upgradeRetry
		decision.retryRequest = retry
	default:
		decision.action = upgradeWaitForRetry
	}
	// A snapshot can fail independently of an otherwise active rollout.
	// Do not discard a retry before its replacement reservation commits.
	if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob != "" && p.SnapshotRetry != retry && !p.SnapshotComplete {
		return decision
	}
	if decision.retryRequest == "" {
		decision.acknowledgements.Retry = retry
	}
	return decision
}

func startedAttempt(progress *openbaov1alpha1.UpgradeProgress) bool {
	return progress.ExecutionID != "" || progress.StartedAt != nil || len(progress.CompletedPods) > 0 || progress.LastStepDownTime != nil
}

// Only an unhandled request can authorize cleanup without a reliable start time.
func legacyCleanupRetry(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if progress := cluster.Status.Upgrade; progress != nil && progress.ExecutionID == "" {
		return upgrade.PendingRequests(cluster).Retry
	}
	return ""
}
