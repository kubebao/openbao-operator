package operations

import "github.com/kubebao/openbao-operator/client/evidence"

// RestartBlocker identifies one restriction on a guarded rolling restart.
type RestartBlocker string

const (
	// RestartGenerationUnconfirmed means status has not acknowledged the current generation.
	RestartGenerationUnconfirmed RestartBlocker = "generation_unconfirmed"
	// RestartPaused means reconciliation is requested paused.
	RestartPaused RestartBlocker = "paused"
	// RestartPauseUnknown means the pause setting is unavailable.
	RestartPauseUnknown RestartBlocker = "pause_unknown"
	// RestartRequestedStrategy means the requested strategy is not RollingUpdate.
	RestartRequestedStrategy RestartBlocker = "requested_strategy_unsupported"
	// RestartEffectiveStrategy means the accepted strategy is not RollingUpdate.
	RestartEffectiveStrategy RestartBlocker = "effective_strategy_unsupported"
	// RestartStrategyUnknown means at least one required strategy is unavailable.
	RestartStrategyUnknown RestartBlocker = "strategy_unknown"
	// RestartBlueGreen means blue-green status is present, even if idle.
	RestartBlueGreen RestartBlocker = "blue_green"
	// RestartBlueGreenUnknown means the client cannot exclude blue-green status.
	RestartBlueGreenUnknown RestartBlocker = "blue_green_unknown"
	// RestartOperationLock means the operator reports a lock.
	RestartOperationLock RestartBlocker = "operation_lock"
	// RestartOperationLockUnknown means the client cannot exclude a lock.
	RestartOperationLockUnknown RestartBlocker = "operation_lock_unknown"
	// RestartRestoreHold means the cluster carries a restore hold.
	RestartRestoreHold RestartBlocker = "restore_hold"
	// RestartRestoreHoldUnknown means the restore hold annotation is invalid.
	RestartRestoreHoldUnknown RestartBlocker = "restore_hold_unknown"
	// RestartBreakGlass means the operator reports active break-glass restrictions.
	RestartBreakGlass RestartBlocker = "break_glass"
	// RestartBreakGlassUnknown means the client cannot establish break-glass status.
	RestartBreakGlassUnknown RestartBlocker = "break_glass_unknown"
)

// Summary describes the restriction without retaining provider text or annotation values.
func (b RestartBlocker) Summary() string {
	switch b {
	case RestartGenerationUnconfirmed:
		return "The operator has not confirmed the current cluster generation."
	case RestartPaused:
		return "Cluster reconciliation is paused."
	case RestartPauseUnknown:
		return "The pause setting is unknown."
	case RestartRequestedStrategy:
		return "The requested upgrade strategy must be RollingUpdate."
	case RestartEffectiveStrategy:
		return "The accepted upgrade strategy must be RollingUpdate."
	case RestartStrategyUnknown:
		return "Both requested and accepted upgrade strategies must be known."
	case RestartBlueGreen:
		return "The operator reports blue-green status."
	case RestartBlueGreenUnknown:
		return "Blue-green status is unknown."
	case RestartOperationLock:
		return "The operator reports an operation lock."
	case RestartOperationLockUnknown:
		return "Operation lock status is unknown."
	case RestartRestoreHold:
		return "The cluster has a restore hold."
	case RestartRestoreHoldUnknown:
		return "Restore hold status is unknown."
	case RestartBreakGlass:
		return "Break-glass restrictions are active."
	case RestartBreakGlassUnknown:
		return "Break-glass status is unknown."
	default:
		return "The restart restriction is unknown."
	}
}

// RestartBlockers explains the state and strategy checks in PrepareRestart and
// AssessRestart. An empty result grants no permission and cannot replace plan validation.
func RestartBlockers(cluster evidence.Cluster) []RestartBlocker {
	blockers := []RestartBlocker{}
	if cluster.Acknowledgement() != evidence.GenerationCurrent {
		blockers = append(blockers, RestartGenerationUnconfirmed)
	}
	switch {
	case cluster.Paused.Value == nil:
		blockers = append(blockers, RestartPauseUnknown)
	case *cluster.Paused.Value:
		blockers = append(blockers, RestartPaused)
	}
	blockers = append(blockers, restartStrategyBlockers(cluster)...)
	for _, field := range []struct {
		state            evidence.ObjectState
		present, unknown RestartBlocker
	}{
		{cluster.BlueGreen.State, RestartBlueGreen, RestartBlueGreenUnknown},
		{cluster.OperationLock.State, RestartOperationLock, RestartOperationLockUnknown},
	} {
		switch field.state {
		case evidence.ObjectAbsent, evidence.ObjectNull:
		case evidence.ObjectReported:
			blockers = append(blockers, field.present)
		default:
			blockers = append(blockers, field.unknown)
		}
	}
	switch cluster.RestoreHold.State {
	case evidence.ValueUnknown:
	case evidence.ValueReported:
		blockers = append(blockers, RestartRestoreHold)
	default:
		blockers = append(blockers, RestartRestoreHoldUnknown)
	}
	switch cluster.BreakGlass.State {
	case evidence.ObjectAbsent, evidence.ObjectNull:
	case evidence.ObjectReported:
		if active := cluster.BreakGlass.Active.Value; active == nil {
			blockers = append(blockers, RestartBreakGlassUnknown)
		} else if *active {
			blockers = append(blockers, RestartBreakGlass)
		}
	default:
		blockers = append(blockers, RestartBreakGlassUnknown)
	}
	return blockers
}

func restartStrategyBlockers(cluster evidence.Cluster) []RestartBlocker {
	var blockers []RestartBlocker
	unknown := false
	for _, field := range []struct {
		value       evidence.Text
		unsupported RestartBlocker
	}{
		{cluster.UpgradeStrategy, RestartRequestedStrategy},
		{cluster.AcceptedUpgradeStrategy, RestartEffectiveStrategy},
	} {
		if field.value.State != evidence.ValueReported || field.value.Value == nil {
			unknown = true
		} else if !textEquals(field.value, "RollingUpdate") {
			blockers = append(blockers, field.unsupported)
		}
	}
	if unknown {
		blockers = append(blockers, RestartStrategyUnknown)
	}
	return blockers
}
