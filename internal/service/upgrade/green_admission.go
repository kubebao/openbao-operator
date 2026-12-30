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
	if core.CurrentBlueGreenPhase(before) != api.PhaseIdle && before.Commitment == nil {
		return nil // In-flight attempts from an older operator use their original reservation rules.
	}
	if !currentGreenRequest(observed, live) {
		return fmt.Errorf("blue/green request changed before admission")
	}
	return nil
}

func currentGreenRequest(observed, live *api.OpenBaoCluster) bool {
	return live.UID == observed.UID && live.Generation == observed.Generation && live.DeletionTimestamp.IsZero() && !live.Spec.Paused &&
		live.Status.CurrentVersion == observed.Status.CurrentVersion && live.Status.Upgrade == nil &&
		(live.Status.BreakGlass == nil || !live.Status.BreakGlass.Active)
}

func greenID(status *api.BlueGreenStatus) string {
	if status == nil {
		return ""
	}
	return status.OperationID
}

// PublishedPromotion returns the public offer ID for this execution and
// candidate. A private checkpoint alone cannot authorize promotion.
func PublishedPromotion(c *api.OpenBaoCluster, binding string) string {
	bg, ops := c.Status.BlueGreen, c.Status.Operations
	if bg == nil || ops == nil || ops.Upgrade == nil || ops.Upgrade.Active == nil {
		return ""
	}
	offer := currentOffer(bg)
	a := ops.Upgrade.Active
	if offer != nil && bg.Commitment.Promotion.Binding == binding && a.ExecutionID == bg.OperationID &&
		a.Strategy == api.UpdateStrategyBlueGreen && a.TargetVersion == bg.GreenVersion && a.Stage == api.UpgradeStageAwaitingPromotion &&
		a.Promotion != nil && *a.Promotion == *offer {
		return offer.ID
	}
	return ""
}

// Recheck the public offer before replacing it with the decision. A receipt
// for an obsolete answer must never be treated as approval.
func checkPromotion(before, decided, live *api.OpenBaoCluster, pending RequestAcknowledgements) error {
	bg := decided.Status.BlueGreen
	if bg == nil || bg.Commitment == nil || bg.Phase != api.PhasePromoting || core.CurrentBlueGreenPhase(before.Status.BlueGreen) != api.PhaseSyncing {
		return nil
	}
	p := bg.Commitment.Promotion
	if p == nil || !p.Accepted || p.ID == "" || p.Binding == "" {
		return fmt.Errorf("missing accepted Green promotion")
	}
	if bg.ManualPromotionRequired && (pending.Promote != p.ID || PendingRequests(live).Promote != p.ID || PublishedPromotion(live, p.Binding) != p.ID) {
		return fmt.Errorf("promotion approval no longer matches the offered candidate")
	}
	return nil
}

// A new execution reserves its snapshot in Idle or enters DeployingGreen
// directly. Check both writes against the lock the workflow just acquired.
func checkGreenAdmission(before, decided, live *api.OpenBaoCluster) error {
	old, next := before.Status.BlueGreen, decided.Status.BlueGreen
	idle := core.CurrentBlueGreenPhase(next) == api.PhaseIdle
	if next != nil && next.Commitment != nil && !idle {
		// On each conflict retry the same execution, reservation and request
		// must still authorize admission, validation and promotion.
		return checkGreenAuthority(before, decided, live)
	}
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
	return checkGreenAuthority(before, decided, live)
}

func checkGreenAuthority(before, decided, live *api.OpenBaoCluster) error {
	if !core.IsUpgradeOperationLockHeldByUs(decided.Status.OperationLock) ||
		!decided.Status.OperationLock.SameReservation(live.Status.OperationLock) {
		return fmt.Errorf("upgrade lock changed before blue/green admission")
	}
	return CheckGreenReservation(before, live)
}
