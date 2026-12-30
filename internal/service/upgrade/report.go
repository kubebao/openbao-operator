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
func ReportRolling(status *api.OpenBaoClusterStatus, before *api.UpgradeProgress) {
	progress := status.Upgrade
	if before != nil && (progress == nil || before.ExecutionID != progress.ExecutionID) {
		publishRolling(status, before, before, true)
	}
	if progress != nil {
		publishRolling(status, progress, before, false)
	}
}

// The readiness deadline can restart after a snapshot. Preserve the time
// first reported for this execution, including a failure retained on retry.
func rollingStart(report *api.UpgradeReport, progress, before *api.UpgradeProgress) *metav1.Time {
	if active := report.Active; active != nil && active.Strategy == api.UpdateStrategyRollingUpdate && active.ExecutionID == progress.ExecutionID {
		return active.StartedAt.DeepCopy()
	}
	if last := report.Last; last != nil && last.Strategy == api.UpdateStrategyRollingUpdate && last.ExecutionID == progress.ExecutionID {
		return last.StartedAt.DeepCopy()
	}
	start := progress.StartedAt
	if before != nil && before.ExecutionID == progress.ExecutionID && before.StartedAt != nil {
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
	execution := api.UpgradeExecution{
		ExecutionID: progress.ExecutionID, Strategy: api.UpdateStrategyRollingUpdate,
		FromVersion: progress.FromVersion, TargetVersion: progress.TargetVersion, StartedAt: rollingStart(report, progress, before),
	}
	report.Active = nil
	switch {
	case UpgradeFailed(progress):
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeFailed,
			Reason: UpgradeFailureReason(progress), FinishedAt: UpgradeFailureAt(progress).DeepCopy()}
	case progress.CompletedAt != nil && status.CurrentVersion == progress.TargetVersion:
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeSucceeded, FinishedAt: progress.CompletedAt.DeepCopy()}
	case retired:
		now := metav1.Now()
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeCancelled, FinishedAt: &now}
	default:
		report.Active = &api.ActiveUpgrade{UpgradeExecution: execution, Stage: api.UpgradeStageUpdatingVoters}
	}
}
