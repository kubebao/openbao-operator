package upgrade

import (
	"strings"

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
	offer := currentOffer(bg)
	awaiting := observed.AwaitingPromotion && (bg.Commitment == nil || offer != nil)
	stage := blueGreenStage(bg.Phase, awaiting)
	execution, ok := greenExecution(before, bg.OperationID, bg.GreenVersion)
	if !ok || stage == "" {
		return
	}
	if bg.Phase == api.PhaseDeployingGreen && (before.BlueGreen == nil || before.BlueGreen.Phase == api.PhaseIdle) {
		execution.StartedAt = bg.StartTime.DeepCopy()
	}
	active := &api.ActiveUpgrade{UpgradeExecution: execution, Stage: stage}
	if stage == api.UpgradeStageAwaitingPromotion {
		active.Promotion = offer
	}
	upgradeReport(after).Active = active
}

// PromotionPrefix distinguishes a revision-bound offer from a legacy request token.
const PromotionPrefix = "p1-"

// BlueGreenCommitmentPrefix identifies operations that persist accepted inputs.
const BlueGreenCommitmentPrefix = "bg-v2-" + PromotionPrefix

// A phase can survive invalidation of the validation evidence. Only a
// previously saved offer can supply the ID that an administrator must echo.
func currentOffer(bg *api.BlueGreenStatus) *api.PromotionOffer {
	if bg == nil || bg.Commitment == nil || bg.Phase != api.PhaseSyncing || !bg.ManualPromotionRequired || bg.GreenRevision == "" {
		return nil
	}
	p := bg.Commitment.Promotion
	if p == nil || p.Accepted || !strings.HasPrefix(p.ID, PromotionPrefix) || len(p.ID) == len(PromotionPrefix) || p.Binding == "" {
		return nil
	}
	return &api.PromotionOffer{ID: p.ID, GreenRevision: bg.GreenRevision}
}

func greenExecution(before *api.OpenBaoClusterStatus, id, target string) (api.UpgradeExecution, bool) {
	if id == "" || target == "" || before.CurrentVersion == "" {
		return api.UpgradeExecution{}, false
	}
	execution := api.UpgradeExecution{
		ExecutionID: id, Strategy: api.UpdateStrategyBlueGreen,
		FromVersion: before.CurrentVersion, TargetVersion: target,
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
	// Completion can recover the exact version from a matching revision.
	// Older checkpoints may contain the spelling used in a Pod label.
	target := bg.GreenVersion
	if outcome == api.UpgradeSucceeded && next.GreenVersion != "" {
		target = next.GreenVersion
	}
	execution, ok := greenExecution(before, bg.OperationID, target)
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
