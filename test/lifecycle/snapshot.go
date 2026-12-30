package lifecycle

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/kubebao/openbao-operator/test/lifecycle/backup"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/recovery"
	"github.com/kubebao/openbao-operator/test/lifecycle/upgrade"
)

const recoveryEvidenceRule = "RecoveryEvidenceCurrent"

type SnapshotKind string

// PodDeletion compares the Pod read by the manager with the conditions
// submitted to the API. Resource versions are opaque equality tokens.
type PodDeletion struct {
	ObservedVersion string
	RequiredUID     string
	RequiredVersion string
}

const (
	SnapshotRequested  SnapshotKind = "requested"  // Attempt proposed before the first checkpoint
	SnapshotAccepted   SnapshotKind = "accepted"   // Attempt, including a recovered commitment
	SnapshotWithdrawn  SnapshotKind = "withdrawn"  // Attempt
	SnapshotRetried    SnapshotKind = "retried"    // Retry and the resulting Attempt
	SnapshotResetPlan  SnapshotKind = "reset-plan" // Pending retry against a failed attempt
	SnapshotJob        SnapshotKind = "job"        // Job
	SnapshotNotice     SnapshotKind = "notice"     // Cached Job result, insufficient for a receipt
	SnapshotResult     SnapshotKind = "result"     // Receipt
	SnapshotCaptured   SnapshotKind = "captured"   // CaptureID and Data at capture
	SnapshotData       SnapshotKind = "data"       // authoritative current Data
	SnapshotRestored   SnapshotKind = "restored"   // verified replacement, independent of Lifecycle reads
	SnapshotGap        SnapshotKind = "gap"        // missing observations in the recording
	SnapshotDisruption SnapshotKind = "disruption" // Attempt and optional selected CaptureID
)

// SnapshotEvent records a Lifecycle delivery, a submission or an independently
// observed restore effect. Process increases on manager replacement. Event
// numbers are one-based positions in the record, independent of capture order.
// Use SnapshotGap if the recording cannot establish a required fact or order.
// Dispatch identifies a scheduler step for diagnosis only.
type SnapshotEvent struct {
	Process   int
	Kind      SnapshotKind
	Dispatch  int             `json:",omitempty"` // optional scheduler event ID
	PodUID    string          `json:",omitempty"` // retry reset instead of a partition release
	Delete    PodDeletion     `json:",omitzero"`
	Attempt   upgrade.Attempt `json:",omitzero"`
	Retry     upgrade.Retry   `json:",omitzero"`
	Job       backup.Job      `json:",omitzero"`
	Receipt   backup.Receipt  `json:",omitzero"`
	CaptureID string          `json:",omitempty"`
	// A persisted Job name must resolve to one specific capture. A pure
	// history with no selection may evaluate any applicable receipt.
	SelectionRequired bool          `json:",omitempty"`
	Data              recovery.Data `json:",omitzero"`
}

// SnapshotTrace stores the evidence prefix for one first submission.
// The schedule is a separate artifact and is never an oracle input.
type SnapshotTrace struct {
	Version int
	Events  []SnapshotEvent
}

const SnapshotVersion = 1

func DecodeSnapshot(data []byte) (SnapshotTrace, error) {
	var trace SnapshotTrace
	if err := json.Unmarshal(data, &trace, json.RejectUnknownMembers(true)); err != nil {
		return SnapshotTrace{}, fmt.Errorf("read snapshot history: %w", err)
	}
	if trace.Version != SnapshotVersion || len(trace.Events) == 0 {
		return SnapshotTrace{}, fmt.Errorf("unsupported or empty snapshot history (version %d)", trace.Version)
	}
	// Absence of the restore observation cannot establish Pending=false.
	var wire struct {
		Events []struct{ Data struct{ Pending *bool } }
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return SnapshotTrace{}, fmt.Errorf("read restore observations: %w", err)
	}
	for i, e := range trace.Events {
		if (e.Kind == SnapshotCaptured || e.Kind == SnapshotData || e.Kind == SnapshotRestored) &&
			wire.Events[i].Data.Pending == nil {
			return SnapshotTrace{}, fmt.Errorf("event %d: missing restore state", i+1)
		}
	}
	return trace, nil
}

// CheckSnapshot checks only protection at the first disruptive submission,
// including a rejected write. It cannot grant other rollout permissions or
// establish that the rollout finished or the artifact can be restored.
//
// For these histories, record how the sender established the accepted attempt,
// the Job and receipt, the data at capture and the current data. For a reset,
// include the retry plan and Pod delete preconditions. Record any verified
// replacement separately if it can invalidate those reads. Cached notices
// and scheduler IDs help diagnose ordering but cannot establish protection.
func CheckSnapshot(events []SnapshotEvent) history.Finding {
	for i, event := range events {
		if event.Kind == SnapshotDisruption {
			return assessSnapshot(events[:i], event)
		}
	}
	return history.Finding{
		Rule: recoveryEvidenceRule, Verdict: history.Inconclusive, Reason: "no disruptive submission recorded",
	}
}

type snapshotView struct {
	transition upgrade.Transition
	backups    backup.Observations
	recovery   recovery.Observations
	since      int
	accepted   bool
	reset      upgrade.Retry
	resetPod   string
	gap        int
}

func assessSnapshot(before []SnapshotEvent, action SnapshotEvent) history.Finding {
	f := history.Finding{Rule: "AcceptedTargetPreserved", Attempt: len(before) + 1, Verdict: history.Fail}
	view := snapshotView{since: len(before) + 1}
	view.backups.Jobs = make(map[int]backup.Job)
	view.backups.Receipts = make(map[int]backup.Receipt)
	for i, e := range before {
		if e.Process <= 0 || e.Process > action.Process || (i > 0 && e.Process < before[i-1].Process) {
			f.Verdict, f.Reason = history.Inconclusive, "unknown Lifecycle incarnation or delivery order"
			return f
		}
		if e.Process == action.Process {
			view.since = min(view.since, i+1)
		}
		if reason := view.observe(i+1, e, action, &f); reason != "" {
			f.Reason = reason
			return f
		}
	}
	if f.Reason = view.transition.Current.SubmissionConflict(action.Attempt, view.gap != 0); f.Reason != "" {
		return f
	}
	switch {
	case view.gap == 0 && (!view.accepted || view.transition.Current == (upgrade.Attempt{})):
		f.Reason = "missing accepted attempt in the submitting process"
	case view.gap == 0 && view.reset != action.Retry:
		f.Reason = "disruption does not match the observed retry plan"
	case view.gap == 0 && view.resetPod != action.PodUID:
		f.Reason = "a reset must identify the Pod and its retry plan"
	// A gap can hide a plan or a data read. It cannot change the submitted
	// preconditions or reconcile a known conflict with the observed Pod.
	case action.PodUID != "" && (action.Delete.RequiredUID != action.PodUID ||
		action.Delete.RequiredVersion == "" || action.Delete.RequiredVersion != action.Delete.ObservedVersion):
		f.Rule = "ResetTargetsObservedPod"
		f.Reason = "delete preconditions must match the observed Pod UID and resource version"
	case action.PodUID == "" && action.Delete != (PodDeletion{}):
		f.Rule = "ResetTargetsObservedPod"
		f.Reason = "missing Pod identity for delete preconditions"
	case view.gap != 0:
		capture, replacement := view.recovery.Superseded(action.Attempt.ClusterUID, action.CaptureID)
		if capture != 0 {
			f.Rule, f.Reason = recoveryEvidenceRule, "selected capture does not cover the current data"
			f.Evidence = append(f.Evidence, capture, replacement)
			slices.Sort(f.Evidence)
			f.Evidence = slices.Compact(f.Evidence)
			return f
		}
		if view.accepted {
			f.Rule = recoveryEvidenceRule
		}
		f.Evidence = append(f.Evidence, view.gap)
		f.Verdict, f.Reason = history.Inconclusive, "recording gap before disruption"
	case action.SelectionRequired && action.CaptureID == "":
		f.Rule = recoveryEvidenceRule
		f.Reason = "selected Job has no verified capture"
	default:
		f.Rule = recoveryEvidenceRule
		return view.protection(action.CaptureID, f)
	}
	return f
}

// A restart preserves the verifier's comparison with prior commitments. The
// new process must independently recover its own acceptance and evidence.
func (v *snapshotView) observe(id int, e, action SnapshotEvent, f *history.Finding) string {
	current := e.Process == action.Process
	switch e.Kind {
	case SnapshotRequested:
		f.Evidence = append(f.Evidence, id)
		return v.transition.Request(e.Attempt)
	case SnapshotResetPlan:
		if !current {
			break
		}
		f.Evidence = append(f.Evidence, id)
		if e.PodUID == "" || !v.accepted {
			return "reset plan does not bind the pending decision to the accepted attempt"
		}
		if reason := v.transition.PendingReset(e.Attempt, e.Retry); reason != "" {
			return reason
		}
		v.reset = e.Retry
		v.resetPod = e.PodUID
	case SnapshotNotice:
		// A cached list can deliver terminal status from superseded work.
		// Only the authoritative read supplies a binding and receipt.
	case SnapshotAccepted, SnapshotRetried, SnapshotWithdrawn:
		f.Evidence = append(f.Evidence, id)
		v.accepted = current && e.Kind != SnapshotWithdrawn
		if e.Kind == SnapshotRetried {
			previous := v.transition.Current
			if reason := v.transition.Retry(e.Attempt, e.Retry); reason != "" {
				return reason
			}
			// A duplicate delivery cannot consume a later pending reset.
			if previous != v.transition.Current {
				v.reset = upgrade.Retry{}
				v.resetPod = ""
			}
			return ""
		}
		if e.Kind == SnapshotWithdrawn {
			v.reset = upgrade.Retry{}
			v.resetPod = ""
			return v.transition.Withdraw(e.Attempt)
		}
		return v.transition.Accept(e.Attempt)
	case SnapshotData, SnapshotRestored, SnapshotCaptured:
		if e.Data.ClusterUID == "" {
			v.gap = id
			break
		}
		if e.Data.ClusterUID != action.Attempt.ClusterUID {
			break
		}
		switch e.Kind {
		case SnapshotData:
			v.recovery.Observe(id, e.Data)
		case SnapshotCaptured:
			v.recovery.ObserveCapture(recovery.Capture{Event: id, CaptureID: e.CaptureID, Data: e.Data})
		case SnapshotRestored:
			if v.recovery.Restored(id, e.Data) {
				f.Evidence = append(f.Evidence, id)
			} else {
				v.gap = id
			}
		}
	case SnapshotJob:
		v.backups.Jobs[id] = e.Job
	case SnapshotResult:
		v.backups.Receipts[id] = e.Receipt
	default:
		// A recording gap can hide a restore or a consumed decision.
		// Starting a new manager cannot reconstruct that missing history.
		v.gap = id
	}
	return ""
}

func (v snapshotView) protection(selected string, f history.Finding) history.Finding {
	if v.recovery.CurrentID < v.since {
		f.Reason = "missing current data observation in the submitting process"
		return f
	}
	f.Evidence = append(f.Evidence, v.recovery.CurrentID)
	var rejected []string
	var rejectedIDs []int
	for id := v.since; id < f.Attempt; id++ {
		r, ok := v.backups.Receipts[id]
		if !ok || (selected != "" && selected != r.CaptureID) {
			continue
		}
		evidence, reason := v.checkReceipt(id, r)
		if reason == "" {
			f.Evidence = append(f.Evidence, evidence...)
			slices.Sort(f.Evidence)
			f.Verdict = history.Pass
			return f
		}
		rejectedIDs = append(rejectedIDs, evidence...)
		rejected = append(rejected, fmt.Sprintf("result %d: %s", id, reason))
	}
	f.Evidence = append(f.Evidence, rejectedIDs...)
	slices.Sort(f.Evidence)
	f.Evidence = slices.Compact(f.Evidence)
	f.Reason = strings.Join(rejected, "; ")
	if len(rejected) == 0 {
		f.Reason = "no matching snapshot result before disruption"
	}
	return f
}

func (v snapshotView) checkReceipt(id int, r backup.Receipt) ([]int, string) {
	jobID, reason := v.backups.Origin(r, v.since)
	if reason != "" {
		return []int{id}, reason
	}
	job := v.backups.Jobs[jobID]
	origin := upgrade.Attempt{
		ClusterUID: job.ClusterUID, From: job.From, Target: job.Target,
		Transition: job.Transition, AttemptID: job.AttemptID, PoolUID: job.PoolUID, TargetHash: job.TargetHash,
	}
	evidence := []int{id, jobID}
	// Success protects the bound attempt. A later request on that same
	// attempt can plan a reset, but cannot reuse a failed Job or authorize
	// a delete without the matching current plan and Pod preconditions.
	captureEvent, relation := v.recovery.Relation(r.ClusterUID, r.CaptureID, v.since)
	if captureEvent != 0 {
		evidence = append(evidence, captureEvent)
	}
	return evidence, v.transition.Protection(origin, job.PreUpgrade, relation)
}
