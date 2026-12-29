package upgrade

import (
	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// Derive counters from committed transitions so a conflict or a restart in
// the same phase cannot count another attempt. The phase timer resets at
// each step. Only the execution report has the duration of the whole upgrade.
func (m *Metrics) observeBlueGreen(before, after *api.OpenBaoClusterStatus, outcome api.UpgradeOutcome) {
	if !after.Initialized {
		SetTerminalProgressMetrics(m, UpgradeStatusNone)
		return
	}
	if core.CurrentBlueGreenPhase(after.BlueGreen) != api.PhaseIdle {
		SetRunningProgressMetrics(m, after.BlueGreen.GreenReplicas, 0, 0)
		m.observeGreenStep(before.BlueGreen, after.BlueGreen)
		return
	}
	SetInactiveProgressMetrics(m)
	if core.CurrentBlueGreenPhase(before.BlueGreen) == api.PhaseIdle {
		return
	}
	switch outcome {
	case api.UpgradeSucceeded:
		m.IncrementSuccess(string(api.UpdateStrategyBlueGreen))
		m.SetStatus(UpgradeStatusSuccess)
	case api.UpgradeRolledBack:
		m.SetStatus(UpgradeStatusFailed)
	case "", api.UpgradeCancelled, api.UpgradeFailed:
		return
	default:
		return
	}
	m.observeGreenDuration(before.BlueGreen.OperationID, after.Operations, outcome)
}

func (m *Metrics) observeGreenStep(before, after *api.BlueGreenStatus) {
	previous, current := core.CurrentBlueGreenPhase(before), after.Phase
	const strategy = string(api.UpdateStrategyBlueGreen)
	if previous == api.PhaseIdle {
		m.IncrementTotal(strategy)
	}
	if previous != api.PhaseDemotingBlue && current == api.PhaseDemotingBlue {
		m.IncrementStepDownTotal()
	}
	if previous == api.PhaseDemotingBlue && after.LastJobFailure != "" && after.LastJobFailure != before.LastJobFailure {
		m.IncrementStepDownFailures()
	}
	if RecoveryForPhase(previous) != RecoveryUnderway && RecoveryForPhase(current) == RecoveryUnderway {
		m.IncrementRollback(strategy)
		m.IncrementFailure(strategy)
	}
}

func (m *Metrics) observeGreenDuration(id string, ops *api.ClusterOperationsStatus, outcome api.UpgradeOutcome) {
	if id == "" || ops == nil || ops.Upgrade == nil {
		return
	}
	last := ops.Upgrade.Last
	if last == nil || last.ExecutionID != id || last.Strategy != api.UpdateStrategyBlueGreen || last.Outcome != outcome ||
		last.StartedAt.IsZero() || last.FinishedAt.IsZero() || last.FinishedAt.Before(last.StartedAt) {
		return
	}
	m.RecordDuration(last.FinishedAt.Sub(last.StartedAt.Time).Seconds(), last.FromVersion, last.TargetVersion)
}
