package upgrade

import (
	"fmt"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

// ReconcileResult identifies the requests and observations from one upgrade workflow.
type ReconcileResult struct {
	recon.Result
	Acknowledgements RequestAcknowledgements
	BlueGreen        *BlueGreenObservation
}

// BlueGreenObservation reports decisions that the phase alone cannot convey.
// Only the workflow that completes an attempt can report its outcome.
type BlueGreenObservation struct {
	AwaitingPromotion bool
	Outcome           openbaov1alpha1.UpgradeOutcome
}

// RequestAcknowledgements contains the exact request tokens handled during a
// reconcile pass. Empty fields leave the corresponding observed status unchanged.
// Keep this intent separate from cluster status: checkpoint read-back replaces
// observed status before the workflow commits the transition.
type RequestAcknowledgements struct {
	Retry    string
	Promote  string
	Rollback string
}

// IsEmpty reports whether there are no request tokens to acknowledge.
func (a RequestAcknowledgements) IsEmpty() bool {
	return strings.TrimSpace(a.Retry) == "" &&
		strings.TrimSpace(a.Promote) == "" &&
		strings.TrimSpace(a.Rollback) == ""
}

// Merge adds acknowledgements from a later sub-reconciler without clearing
// tokens handled by an earlier one.
func (a *RequestAcknowledgements) Merge(next RequestAcknowledgements) {
	if token := strings.TrimSpace(next.Retry); token != "" {
		a.Retry = token
	}
	if token := strings.TrimSpace(next.Promote); token != "" {
		a.Promote = token
	}
	if token := strings.TrimSpace(next.Rollback); token != "" {
		a.Rollback = token
	}
}

// ForRollbackHold preserves concurrent receipts for requests ignored during
// rollback. The failed Job requires a hold independently of those requests.
func (a RequestAcknowledgements) ForRollbackHold(observed, live *openbaov1alpha1.OpenBaoCluster) RequestAcknowledgements {
	if lastHandledPromote(live) != lastHandledPromote(observed) {
		a.Promote = ""
	}
	if lastHandledRollback(live) != lastHandledRollback(observed) {
		a.Rollback = ""
	}
	return a
}

// ApplyTo checks all handled requests before recording any of them. Each live
// receipt must match the observed value or the token being recorded.
func (a RequestAcknowledgements) ApplyTo(observed, live *openbaov1alpha1.OpenBaoCluster) error {
	canRecord := func(token, before, current string) bool {
		token = strings.TrimSpace(token)
		return token == "" || current == before || current == token
	}
	if !canRecord(a.Retry, lastHandledRetry(observed), lastHandledRetry(live)) ||
		!canRecord(a.Promote, lastHandledPromote(observed), lastHandledPromote(live)) ||
		!canRecord(a.Rollback, lastHandledRollback(observed), lastHandledRollback(live)) {
		return fmt.Errorf("upgrade request acknowledgement changed during reconciliation")
	}
	if token := strings.TrimSpace(a.Retry); token != "" {
		MarkRetryRequestHandled(&live.Status, token)
	}
	if token := strings.TrimSpace(a.Promote); token != "" {
		MarkPromoteRequestHandled(&live.Status, token)
	}
	if token := strings.TrimSpace(a.Rollback); token != "" {
		MarkRollbackRequestHandled(&live.Status, token)
	}
	return nil
}
