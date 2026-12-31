package upgrade

import (
	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// RecordOutcome keeps the result of an attempt that the current write ends.
// The arguments are the records that the write replaces. The last result
// stays in place while a later attempt runs.
func RecordOutcome(status *api.OpenBaoClusterStatus, before *api.UpgradeProgress, prior *api.RollingPreparation) {
	progress := status.Upgrade
	if before == nil && progress == nil {
		// A preparation that is replaced or removed never reached the voters.
		next := status.RollingPreparation()
		if prior != nil && (next == nil || next.Attempt != prior.Attempt) {
			status.LastUpgrade = &api.UpgradeResult{
				ExecutionID: prior.Attempt, FromVersion: prior.FromVersion, TargetVersion: prior.TargetVersion,
				Outcome: api.UpgradeCancelled,
			}
		}
		return
	}
	if before != nil && (progress == nil || before.ExecutionID != progress.ExecutionID) {
		recordExecution(status, before, true)
	}
	if progress != nil {
		recordExecution(status, progress, false)
	}
}

func recordExecution(status *api.OpenBaoClusterStatus, progress *api.UpgradeProgress, retired bool) {
	if progress.ExecutionID == "" || progress.FromVersion == "" || progress.TargetVersion == "" {
		return // Do not assign an identity to a legacy checkpoint.
	}
	result := api.UpgradeResult{
		ExecutionID: progress.ExecutionID, FromVersion: progress.FromVersion, TargetVersion: progress.TargetVersion,
	}
	// The checkpoint wraps the ID that preparation assigned.
	if parsed, ok := parseRollingAttempt(progress.ExecutionID); ok {
		result.ExecutionID = parsed.Attempt
	}
	switch {
	case UpgradeFailed(progress):
		result.Outcome, result.Reason = api.UpgradeFailed, UpgradeFailureReason(progress)
		result.FinishedAt = UpgradeFailureAt(progress).DeepCopy()
	case progress.CompletedAt != nil && status.CurrentVersion == progress.TargetVersion:
		result.Outcome, result.FinishedAt = api.UpgradeSucceeded, progress.CompletedAt.DeepCopy()
	case retired:
		result.Outcome = api.UpgradeCancelled
	default:
		return
	}
	status.LastUpgrade = &result
}
