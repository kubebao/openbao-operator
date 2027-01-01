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
	progress := cluster.Status.Upgrade
	retry := upgrade.PendingRetry(cluster)
	target := portworkload.RollingInputsFor(cluster).Version
	decision := upgradeDecision{}
	sameTarget := progress != nil && target == progress.TargetVersion
	if sameTarget && progress.Failed() {
		// Leave a recovery request pending until an executor accepts it.
		decision.retryRequest = retry
	}
	transition := portworkload.Transition(cluster)
	started := progress != nil && startedAttempt(progress)
	switch {
	case progress == nil:
		decision.action = upgradeIdle
		if cluster.Status.CurrentVersion != "" && !semver.SameVersion(target, cluster.Status.CurrentVersion) {
			decision.action = upgradeStart
		}
	case progress.Failed() && decision.retryRequest == "" && (sameTarget || started):
		// A terminal failure can release its lock after all snapshot workers settle.
		decision.action = upgradeWaitForRetry
	case !sameTarget && started:
		// An older attempt without accepted inputs needs its original request.
		decision.action = upgradeHoldTarget
	case transition == nil && !started:
		decision.action = upgradeReject
	case decision.retryRequest != "":
		// A failed transition can acquire a new execution ID on retry.
		decision.action = upgradeRetry
	case transition != nil && (progress.ExecutionID == "" || progress.StartedAt == nil):
		decision.action = upgradeReject
	default:
		decision.action = upgradeResume
	}
	// A snapshot can fail independently of an otherwise active rollout.
	// Do not discard a retry before its replacement reservation commits.
	if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob != "" && p.SnapshotRetry != retry && !p.SnapshotComplete {
		return decision
	}
	if decision.retryRequest == "" {
		decision.ignoredRetry = retry
	}
	return decision
}

func startedAttempt(progress *openbaov1alpha1.UpgradeProgress) bool {
	return progress.ExecutionID != "" || progress.StartedAt != nil || len(progress.CompletedPods) > 0 || progress.LastStepDownTime != nil
}
