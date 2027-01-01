// Package upgrade checks the accepted rolling transition and its protection.
package upgrade

// Attempt identifies one execution of an accepted transition. From and Target
// identify the source and accepted runtime, independently of later desired edits.
// AttemptID denotes the observed attempt or a stable alias for it. A spec
// generation, retry request or successful Job alone cannot identify it.
type Attempt struct {
	ClusterUID string
	From       string
	Target     string
	Transition string
	AttemptID  string
	// Older recordings omit the voter pool and the target within a version.
	PoolUID    string `json:",omitempty"`
	TargetHash string `json:",omitempty"`
}

func (a Attempt) valid() bool {
	return a.ClusterUID != "" && a.From != "" && a.Target != "" && a.Transition != "" && a.AttemptID != ""
}

// SubmissionConflict checks for contradictions with a known commitment.
// The caller separately checks whether the sender recovered that commitment.
func (a Attempt) SubmissionConflict(action Attempt, gap bool) string {
	if a == (Attempt{}) || a == action {
		return ""
	}
	if a.ClusterUID != action.ClusterUID || a.From != action.From || a.Target != action.Target ||
		a.Transition != action.Transition || a.AttemptID != action.AttemptID {
		return "disruption does not match the accepted installation, source, target, transition and attempt"
	}
	return a.checkPublication(action, gap)
}

// Omission on both sides preserves the narrower claim of a legacy history.
// Once observed, neither identity can be inferred from the version pair.
func (a Attempt) checkPublication(other Attempt, gap bool) string {
	switch {
	case a.PoolUID != "" && other.PoolUID != "" && a.PoolUID != other.PoolUID:
		return "source voter pool differs from the accepted attempt"
	case a.TargetHash != "" && other.TargetHash != "" && a.TargetHash != other.TargetHash:
		return "target hash differs from the accepted attempt"
	case !gap && a.PoolUID != other.PoolUID:
		return "missing source voter pool identity"
	case !gap && a.TargetHash != other.TargetHash:
		return "missing target hash"
	}
	return ""
}

// Retry binds one decision to the attempt it replaces.
type Retry struct {
	DecisionID string
	PreviousID string
}

// Transition retains the accepted attempt and the decisions that can be
// delivered again. Its zero value starts before the first acceptance.
type Transition struct {
	Current Attempt
	request Attempt
	retired map[string]bool
	retries map[string]retryResult
}

type retryResult struct {
	previous Attempt
	next     Attempt
}

// Request tracks the pre-start proposal. It grants no execution authority.
func (t *Transition) Request(a Attempt) string {
	switch {
	case !a.valid():
		return "incomplete proposed transition"
	case t.retired[a.Transition]:
		return "resubmission reuses a withdrawn transition"
	case t.Current != (Attempt{}) && t.Current != a:
		return "proposal cannot replace an accepted transition"
	}
	if t.Current == (Attempt{}) {
		// Editing intent before acceptance supersedes the proposal.
		// A delayed read of its old transition cannot reactivate it.
		if t.request != (Attempt{}) && t.request != a {
			if t.request.ClusterUID != a.ClusterUID || t.request.Transition == a.Transition {
				return "new proposal must identify a fresh transition for this installation"
			}
			t.retire(t.request)
		}
		t.request = a
	}
	return ""
}

func (t *Transition) Accept(a Attempt) string {
	switch {
	case !a.valid():
		return "incomplete accepted transition"
	case t.retired[a.Transition]:
		return "resubmission reuses a withdrawn transition"
	case t.Current != (Attempt{}) && t.Current != a:
		return "accepted transition changed without withdrawal or retry"
	case t.request != (Attempt{}) && t.request != a:
		return "accepted transition differs from the proposed transition"
	}
	t.Current = a
	t.request = Attempt{}
	return ""
}

func (t *Transition) Withdraw(a Attempt) string {
	if !a.valid() || (t.Current != a && t.request != a) {
		return "withdrawal does not match the requested or accepted attempt"
	}
	t.retire(a)
	t.Current = Attempt{}
	t.request = Attempt{}
	return ""
}

func (t *Transition) retire(a Attempt) {
	if t.retired == nil {
		t.retired = make(map[string]bool)
	}
	t.retired[a.Transition] = true
}

// PendingReset permits the repair that precedes retry acknowledgement.
// An acknowledged decision cannot authorize repairs on its successor.
func (t Transition) PendingReset(a Attempt, retry Retry) string {
	if !a.valid() || a != t.Current || retry.DecisionID == "" || retry.PreviousID != a.AttemptID {
		return "reset plan does not bind the pending decision to the accepted attempt"
	}
	if _, used := t.retries[retry.DecisionID]; used {
		return "retry decision already consumed"
	}
	return ""
}

// Retry keeps the transition fixed. A duplicate observation of the same
// decision and outcome after a conflict does not create another attempt.
func (t *Transition) Retry(a Attempt, retry Retry) string {
	if !a.valid() || retry.DecisionID == "" || retry.PreviousID == "" || a.AttemptID == retry.PreviousID {
		return "incomplete retry decision or unchanged attempt"
	}
	previous := a
	previous.AttemptID = retry.PreviousID
	result := retryResult{previous, a}
	if prior, ok := t.retries[retry.DecisionID]; ok {
		if prior == result && t.Current == a {
			return ""
		}
		return "retry decision already consumed"
	}
	if t.Current != previous {
		return "retry does not preserve the accepted source, target and transition"
	}
	for _, prior := range t.retries {
		if prior.previous == a {
			return "retry revives a superseded attempt"
		}
	}
	if t.retries == nil {
		t.retries = make(map[string]retryResult)
	}
	t.retries[retry.DecisionID] = result
	t.Current = a
	return ""
}

// Protection applies the proposed U1/R1 policy to a single verified receipt.
// These histories require a new capture after a failed snapshot. They do not
// decide reuse of an already checkpointed success after a later rollout failure.
func (t Transition) Protection(origin Attempt, preUpgrade bool, relation string) string {
	switch {
	case !preUpgrade:
		return "snapshot was not requested for an upgrade"
	case origin.ClusterUID != t.Current.ClusterUID:
		return "snapshot belongs to another installation"
	case origin.From != t.Current.From || origin.Target != t.Current.Target:
		return "snapshot source or target differs from the accepted runtime"
	case origin.Transition != t.Current.Transition:
		return "snapshot belongs to another transition"
	case origin.AttemptID != t.Current.AttemptID:
		return "snapshot belongs to another attempt"
	}
	if reason := t.Current.checkPublication(origin, false); reason != "" {
		return reason
	}
	return relation
}
