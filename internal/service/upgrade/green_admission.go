package upgrade

import (
	"fmt"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// CheckGreenReservation validates a fresh lock observation. A running
// execution follows its pinned target even when the requested spec changes.
func CheckGreenReservation(observed, live *api.OpenBaoCluster) error {
	if heldRevision(&live.Status) != "" {
		return fmt.Errorf("blue/green retry requires a committed release")
	}
	before, current := observed.Status.BlueGreen, live.Status.BlueGreen
	if observed.Status.AcceptedUpgradeStrategy != live.Status.AcceptedUpgradeStrategy ||
		core.CurrentBlueGreenPhase(before) != core.CurrentBlueGreenPhase(current) || greenID(before) != greenID(current) {
		return fmt.Errorf("blue/green execution changed during reconciliation")
	}
	if core.CurrentBlueGreenPhase(before) != api.PhaseIdle {
		return nil
	}
	if live.Generation != observed.Generation || !live.DeletionTimestamp.IsZero() ||
		live.Status.CurrentVersion != observed.Status.CurrentVersion || live.Status.Upgrade != nil ||
		(live.Status.BreakGlass != nil && live.Status.BreakGlass.Active) {
		return fmt.Errorf("blue/green request changed before admission")
	}
	return nil
}

func greenID(status *api.BlueGreenStatus) string {
	if status == nil {
		return ""
	}
	return status.OperationID
}

// A new execution reserves its snapshot in Idle or enters DeployingGreen
// directly. Check both writes against the lock the workflow just acquired.
func checkGreenAdmission(before, decided, live *api.OpenBaoCluster) error {
	old, next := before.Status.BlueGreen, decided.Status.BlueGreen
	idle := core.CurrentBlueGreenPhase(next) == api.PhaseIdle
	if core.CurrentBlueGreenPhase(old) != api.PhaseIdle {
		// Terminal cleanup releases the lock before publishing Idle. A newly
		// acquired lock must be released by a fresh pass with the pinned target.
		if idle && core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) {
			return fmt.Errorf("upgrade lock was reacquired before blue/green completion")
		}
		return nil
	}
	if idle && (greenID(next) == "" || greenID(old) == greenID(next)) {
		return nil
	}
	if !core.IsUpgradeOperationLockHeldByUs(decided.Status.OperationLock) ||
		!decided.Status.OperationLock.SameReservation(live.Status.OperationLock) {
		return fmt.Errorf("upgrade lock changed before blue/green admission")
	}
	return CheckGreenReservation(before, live)
}
