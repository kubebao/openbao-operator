package upgrade

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func upgradeReport(status *api.OpenBaoClusterStatus) *api.UpgradeReport {
	if status.Operations == nil {
		status.Operations = &api.ClusterOperationsStatus{}
	}
	if status.Operations.Upgrade == nil {
		status.Operations.Upgrade = &api.UpgradeReport{}
	}
	return status.Operations.Upgrade
}

// ReportRolling projects only a checkpoint accepted by the writer. On retry
// the previous failure remains visible until the new attempt finishes.
func ReportRolling(
	status *api.OpenBaoClusterStatus, before *api.UpgradeProgress, prepared *api.RollingPreparation,
) {
	progress := status.Upgrade
	if before == nil && progress == nil {
		reportPreparation(status, prepared)
		return
	}
	// Publication consumes the preparation in the same write. A subsequent
	// reservation belongs to that execution, not a second attempt.
	if before != nil && (progress == nil || before.ExecutionID != progress.ExecutionID) {
		publishRolling(status, before, before, true)
	}
	if progress != nil {
		publishRolling(status, progress, before, false)
	}
}

func reportPreparation(status *api.OpenBaoClusterStatus, prior *api.RollingPreparation) {
	p := status.RollingPreparation()
	if p != nil && !acceptedPreparation(p) {
		return
	}
	if acceptedPreparation(prior) && (p == nil || p.Attempt != prior.Attempt) {
		report := upgradeReport(status)
		report.Active = nil
		report.Last = &api.UpgradeResult{UpgradeExecution: preparedExecution(prior), Outcome: api.UpgradeCancelled}
	}
	if p != nil {
		upgradeReport(status).Active = &api.ActiveUpgrade{
			UpgradeExecution: preparedExecution(p), Stage: preparationStage(p, api.UpgradeStagePreparing),
		}
	}
}

func acceptedPreparation(p *api.RollingPreparation) bool {
	return p != nil && p.Attempt != "" && p.FromVersion != "" && p.TargetVersion != "" &&
		p.PoolUID != "" && p.TargetHash != ""
}

func preparedExecution(p *api.RollingPreparation) api.UpgradeExecution {
	return api.UpgradeExecution{
		ExecutionID: p.Attempt, Strategy: api.UpdateStrategyRollingUpdate,
		FromVersion: p.FromVersion, TargetVersion: p.TargetVersion,
	}
}

// A reservation records a requirement, even before a Job exists. Stopping
// can precede a policy change without ending the accepted attempt.
func preparationStage(p *api.RollingPreparation, next api.UpgradeStage) api.UpgradeStage {
	switch {
	case p.SnapshotStopping:
		return api.UpgradeStagePreparing
	case p.SnapshotJob != "" && !p.SnapshotComplete:
		return api.UpgradeStageTakingSnapshot
	default:
		return next
	}
}

func executionStage(progress *api.UpgradeProgress, p *api.RollingPreparation) api.UpgradeStage {
	// A late reservation binds the full recovery ID. It can only protect
	// the original population before the first voter moves.
	if !acceptedPreparation(p) || p.Attempt != progress.ExecutionID ||
		p.FromVersion != progress.FromVersion || p.TargetVersion != progress.TargetVersion {
		return api.UpgradeStageUpdatingVoters
	}
	if progress.PreUpgradeSnapshotJobName != "" || progress.CompletedAt != nil {
		return api.UpgradeStageUpdatingVoters
	}
	if progress.CurrentPartition <= 0 || len(progress.CompletedPods) != 0 ||
		(progress.Inputs != nil && progress.CurrentPartition != progress.Inputs.Replicas) {
		return api.UpgradeStageUpdatingVoters
	}
	return preparationStage(p, api.UpgradeStageUpdatingVoters)
}

func rollingExecution(report *api.UpgradeReport, progress, before *api.UpgradeProgress) api.UpgradeExecution {
	id := progress.ExecutionID
	if parsed, ok := parseRollingAttempt(id); ok {
		id = parsed.Attempt
	}
	// Older reports exposed the full publication ID. Keep the public value
	// already used for this attempt through completion and retirement.
	matches := func(e api.UpgradeExecution) bool {
		return e.Strategy == api.UpdateStrategyRollingUpdate && e.FromVersion == progress.FromVersion &&
			e.TargetVersion == progress.TargetVersion && (e.ExecutionID == id || e.ExecutionID == progress.ExecutionID)
	}
	if active := report.Active; active != nil && matches(active.UpgradeExecution) {
		// Only the handoff from preparation supplies a new start time.
		if before != nil || active.StartedAt != nil {
			return active.UpgradeExecution
		}
		id = active.ExecutionID
	} else if last := report.Last; last != nil && matches(last.UpgradeExecution) {
		return last.UpgradeExecution
	}
	return api.UpgradeExecution{
		ExecutionID: id, Strategy: api.UpdateStrategyRollingUpdate,
		FromVersion: progress.FromVersion, TargetVersion: progress.TargetVersion,
		StartedAt: rollingStart(progress, before),
	}
}

// The readiness deadline can restart after a snapshot. Preserve the time
// first reported for this execution, including a failure retained on retry.
func rollingStart(progress, before *api.UpgradeProgress) *metav1.Time {
	start := progress.StartedAt
	if before != nil && before.ExecutionID == progress.ExecutionID {
		start = before.StartedAt
	}
	// A recovered checkpoint can predate public reports and already contain
	// the new deadline. Omit a start that cannot belong to this failure.
	if end := UpgradeFailureAt(progress); end != nil && start != nil && end.Before(start) {
		return nil
	}
	return start.DeepCopy()
}

func publishRolling(status *api.OpenBaoClusterStatus, progress, before *api.UpgradeProgress, retired bool) {
	if progress.ExecutionID == "" || progress.FromVersion == "" || progress.TargetVersion == "" {
		return // Do not assign an identity to a legacy checkpoint.
	}
	report := upgradeReport(status)
	execution := rollingExecution(report, progress, before)
	if progress.Inputs != nil && progress.Inputs.Replicas > 0 {
		execution.VoterReplicas = progress.Inputs.Replicas
	}
	report.Active = nil
	switch {
	case UpgradeFailed(progress):
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeFailed,
			Reason: UpgradeFailureReason(progress), FinishedAt: UpgradeFailureAt(progress).DeepCopy()}
	case progress.CompletedAt != nil && status.CurrentVersion == progress.TargetVersion:
		report.Last = &api.UpgradeResult{
			UpgradeExecution: execution, Outcome: api.UpgradeSucceeded, FinishedAt: progress.CompletedAt.DeepCopy(),
		}
	case retired:
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeCancelled}
	default:
		report.Active = &api.ActiveUpgrade{
			UpgradeExecution: execution, Stage: executionStage(progress, status.RollingPreparation()),
		}
	}
}
