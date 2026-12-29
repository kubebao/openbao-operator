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

// forRollbackHold preserves concurrent receipts for requests ignored during
// rollback. The failed Job requires a hold independently of those requests.
func (a RequestAcknowledgements) forRollbackHold(observed, live *openbaov1alpha1.UpgradeRequestStatus) RequestAcknowledgements {
	before, current := receipts(observed), receipts(live)
	if current.Promote != before.Promote {
		a.Promote = ""
	}
	if current.Rollback != before.Rollback {
		a.Rollback = ""
	}
	return a
}

// ApplyTo checks all handled requests before recording any of them. Each live
// receipt must match the observed value or the token being recorded.
func (a RequestAcknowledgements) ApplyTo(observed *openbaov1alpha1.UpgradeRequestStatus, live *openbaov1alpha1.OpenBaoClusterStatus) error {
	canRecord := func(token, before, current string) bool {
		token = strings.TrimSpace(token)
		return token == "" || current == before || current == token
	}
	before, current := receipts(observed), receipts(live.UpgradeRequests)
	if !canRecord(a.Retry, before.Retry, current.Retry) ||
		!canRecord(a.Promote, before.Promote, current.Promote) ||
		!canRecord(a.Rollback, before.Rollback, current.Rollback) {
		return fmt.Errorf("upgrade request acknowledgement changed during reconciliation")
	}
	if token := strings.TrimSpace(a.Retry); token != "" {
		MarkRetryRequestHandled(live, token)
	}
	if token := strings.TrimSpace(a.Promote); token != "" {
		MarkPromoteRequestHandled(live, token)
	}
	if token := strings.TrimSpace(a.Rollback); token != "" {
		MarkRollbackRequestHandled(live, token)
	}
	return nil
}
