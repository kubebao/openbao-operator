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
		publishRolling(status, before, true)
	}
	if progress != nil {
		publishRolling(status, progress, false)
	}
}

func publishRolling(status *api.OpenBaoClusterStatus, progress *api.UpgradeProgress, retired bool) {
	if progress.ExecutionID == "" || progress.FromVersion == "" || progress.TargetVersion == "" {
		return // Do not assign an identity to a legacy checkpoint.
	}
	execution := api.UpgradeExecution{
		ExecutionID: progress.ExecutionID, Strategy: api.UpdateStrategyRollingUpdate,
		FromVersion: progress.FromVersion, TargetVersion: progress.TargetVersion, StartedAt: progress.StartedAt.DeepCopy(),
	}
	report := upgradeReport(status)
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

// reportBlueGreen updates the report from an accepted transition. The phase
// clock restarts at each step. Only the transition into DeployingGreen supplies
// a start time for the whole attempt.
func reportBlueGreen(before, after *api.OpenBaoClusterStatus, observed BlueGreenObservation) {
	// Drop a stale prompt even if the controller cannot recover enough
	// information to publish a result for the previous attempt.
	if ops := after.Operations; ops != nil && ops.Upgrade != nil && ops.Upgrade.Active != nil && ops.Upgrade.Active.Strategy == api.UpdateStrategyBlueGreen {
		ops.Upgrade.Active = nil
	}
	bg := after.BlueGreen
	if bg == nil || bg.Phase == api.PhaseIdle {
		finishBlueGreen(before, after, observed.Outcome)
		return
	}
	stage := blueGreenStage(bg.Phase, observed.AwaitingPromotion)
	execution, ok := greenExecution(before, bg)
	if !ok || stage == "" {
		return
	}
	if bg.Phase == api.PhaseDeployingGreen && (before.BlueGreen == nil || before.BlueGreen.Phase == api.PhaseIdle) {
		execution.StartedAt = bg.StartTime.DeepCopy()
	}
	upgradeReport(after).Active = &api.ActiveUpgrade{UpgradeExecution: execution, Stage: stage}
}

func greenExecution(before *api.OpenBaoClusterStatus, bg *api.BlueGreenStatus) (api.UpgradeExecution, bool) {
	if bg.OperationID == "" || bg.GreenVersion == "" || before.CurrentVersion == "" {
		return api.UpgradeExecution{}, false
	}
	execution := api.UpgradeExecution{
		ExecutionID: bg.OperationID, Strategy: api.UpdateStrategyBlueGreen,
		FromVersion: before.CurrentVersion, TargetVersion: bg.GreenVersion,
	}
	if ops := before.Operations; ops != nil && ops.Upgrade != nil {
		if a := ops.Upgrade.Active; a != nil && a.Strategy == execution.Strategy && a.ExecutionID == execution.ExecutionID {
			execution.FromVersion = a.FromVersion
			execution.StartedAt = a.StartedAt.DeepCopy()
		}
	}
	return execution, true
}

func finishBlueGreen(before, after *api.OpenBaoClusterStatus, outcome api.UpgradeOutcome) {
	bg, next := before.BlueGreen, after.BlueGreen
	if bg == nil || next == nil || bg.Phase == api.PhaseIdle || next.GreenRevision != "" {
		return
	}
	execution, ok := greenExecution(before, bg)
	if !ok {
		return
	}
	switch outcome {
	case api.UpgradeSucceeded:
		if next.BlueRevision == "" || (next.GreenVersion != execution.TargetVersion && after.CurrentVersion != execution.TargetVersion) {
			return
		}
	case api.UpgradeRolledBack:
		if next.BlueRevision != bg.BlueRevision {
			return
		}
	case "", api.UpgradeFailed, api.UpgradeCancelled:
		return
	default:
		return
	}
	now := metav1.Now()
	upgradeReport(after).Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: outcome, FinishedAt: &now}
}

func blueGreenStage(phase api.BlueGreenPhase, awaitingPromotion bool) api.UpgradeStage {
	switch phase {
	case api.PhaseDeployingGreen, api.PhaseJoiningMesh:
		return api.UpgradeStagePreparing
	case api.PhaseSyncing:
		if awaitingPromotion {
			return api.UpgradeStageAwaitingPromotion
		}
		return api.UpgradeStageSyncing
	case api.PhasePromoting, api.PhaseDemotingBlue:
		return api.UpgradeStagePromoting
	case api.PhaseCleanup, api.PhaseRestoringReadReplicas:
		return api.UpgradeStageCleanup
	case api.PhaseRollingBack, api.PhaseRollbackCleanup:
		return api.UpgradeStageRollingBack
	case api.PhaseIdle:
		return ""
	}
	return ""
}
