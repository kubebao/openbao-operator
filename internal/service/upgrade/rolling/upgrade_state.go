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
	upgradeReject       upgradeAction = "reject"
	upgradeHoldTarget   upgradeAction = "hold-target"
	upgradeWaitForRetry upgradeAction = "wait-for-retry"
)

type upgradeDecision struct {
	action       upgradeAction
	retryRequest string
	ignoredRetry string
}

// decideUpgrade selects work from the observed state without changing it.
// The checkpoint acknowledges a retry that authorized work. The workflow
// commits ignored requests even when reconciliation returns an error.
func decideUpgrade(cluster *openbaov1alpha1.OpenBaoCluster) upgradeDecision {
	retry := upgrade.PendingRetry(cluster)
	target := portworkload.RollingInputsFor(cluster).Version
	decision := upgradeDecision{action: upgradeIdle}
	if cluster.Status.Upgrade != nil {
		decision = decideExistingAttempt(cluster, target, retry)
	} else if current := cluster.Status.CurrentVersion; current != "" && !semver.SameVersion(target, current) {
		decision.action = upgradeStart
	}

	// A snapshot can fail independently of an otherwise active rollout.
	// Keep its retry pending until the replacement reservation commits.
	if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob != "" && p.SnapshotRetry != retry && !p.SnapshotComplete {
		return decision
	}
	if decision.retryRequest == "" {
		decision.ignoredRetry = retry
	}
	return decision
}

func decideExistingAttempt(cluster *openbaov1alpha1.OpenBaoCluster, target, retry string) upgradeDecision {
	p := cluster.Status.Upgrade
	started := startedAttempt(p)
	if p.TargetVersion != target {
		// A changed request cannot replace an older attempt or its workers.
		switch {
		case !started:
			return upgradeDecision{action: upgradeReject}
		case p.Failed():
			return upgradeDecision{action: upgradeWaitForRetry}
		default:
			return upgradeDecision{action: upgradeHoldTarget}
		}
	}

	transition := portworkload.Transition(cluster) != nil
	if p.Failed() {
		if retry == "" {
			return upgradeDecision{action: upgradeWaitForRetry}
		}
		// A retry can establish a new transition identity. Keep a request
		// pending even if a legacy checkpoint cannot accept it.
		if !transition && !started {
			return upgradeDecision{action: upgradeReject, retryRequest: retry}
		}
		return upgradeDecision{action: upgradeRetry, retryRequest: retry}
	}
	if !started || transition && (p.ExecutionID == "" || p.StartedAt == nil) {
		return upgradeDecision{action: upgradeReject}
	}
	return upgradeDecision{action: upgradeResume}
}

func startedAttempt(progress *openbaov1alpha1.UpgradeProgress) bool {
	return progress.ExecutionID != "" || progress.StartedAt != nil || len(progress.CompletedPods) > 0 || progress.LastStepDownTime != nil
}
