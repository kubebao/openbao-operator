package lifecycle_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/backup"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/recovery"
	"github.com/kubebao/openbao-operator/test/lifecycle/upgrade"
)

type snapshotEvent = lifecycle.SnapshotEvent

func rollingAttempt() upgrade.Attempt {
	return upgrade.Attempt{ClusterUID: "installation", From: "A", Target: "B", Transition: "U", AttemptID: "one"}
}

func snapshotFacts(a upgrade.Attempt, id string, epoch uint64) (snapshotEvent, snapshotEvent, snapshotEvent) {
	execution := backup.Execution{ClusterUID: a.ClusterUID, ID: "request-" + id, JobUID: "uid-" + id}
	job := backup.Job{
		Execution: execution, PreUpgrade: true, From: a.From, Target: a.Target,
		Transition: a.Transition, AttemptID: a.AttemptID, PoolUID: a.PoolUID, TargetHash: a.TargetHash,
	}
	receipt := backup.Receipt{Execution: execution, CaptureID: id, Succeeded: true}
	data := recovery.Data{ClusterUID: a.ClusterUID, Epoch: epoch}
	return snapshotEvent{Process: 1, Kind: lifecycle.SnapshotJob, Job: job},
		snapshotEvent{Process: 1, Kind: lifecycle.SnapshotResult, Receipt: receipt},
		snapshotEvent{Process: 1, Kind: lifecycle.SnapshotCaptured, CaptureID: id, Data: data}
}

func checkSnapshot(t *testing.T, events []snapshotEvent, want history.Verdict, at int, reason string) history.Finding {
	t.Helper()
	got := lifecycle.CheckSnapshot(events)
	require.Equal(t, want, got.Verdict, "%+v", got)
	require.Equal(t, at, got.Attempt)
	require.Contains(t, got.Reason, reason)
	return got
}

// Regression example from the rolling snapshot E2E case. A policy repair
// leaves the terminal failure in place. Withdrawal and resubmission produce
// a new transition with a distinct Job. No retry decision is issued.
func TestSnapshotWithdrawalAndResubmission(t *testing.T) {
	first := rollingAttempt()
	second := first
	second.Transition = "resubmitted"
	oldJob, failed, _ := snapshotFacts(first, "old", 1)
	failed.Receipt.Succeeded, failed.Receipt.CaptureID = false, ""
	job, success, capture := snapshotFacts(second, "new", 1)
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: first},
		oldJob, failed,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		{Process: 1, Kind: lifecycle.SnapshotWithdrawn, Attempt: first},
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: second},
		job, success, capture,
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: second},
	}
	f := checkSnapshot(t, events, history.Pass, 10, "")
	require.Equal(t, []int{1, 4, 5, 6, 7, 8, 9}, f.Evidence)
	early := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: first}
	checkSnapshot(t, slices.Insert(slices.Clone(events), 4, early), history.Fail, 5, "no successful snapshot")
	events[5].Attempt = first
	checkSnapshot(t, events, history.Fail, 10, "withdrawn transition")
	events[5].Attempt = second
	events[6].Job.JobUID, events[7].Receipt.JobUID = oldJob.Job.JobUID, oldJob.Job.JobUID
	checkSnapshot(t, events, history.Fail, 10, "Job UID")
}

// Proposed U1 scope. One retry decision advances the attempt while preserving
// the accepted transition. A retry that substitutes target C is invalid.
func TestSnapshotExplicitRetry(t *testing.T) {
	first := rollingAttempt()
	next := first
	next.AttemptID = "two"
	retry := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotRetried, Attempt: next,
		Retry: upgrade.Retry{DecisionID: "retry", PreviousID: first.AttemptID}}
	oldJob, late, oldCapture := snapshotFacts(first, "old", 1)
	job, success, capture := snapshotFacts(next, "new", 1)
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: first},
		oldJob, oldCapture, retry, retry,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		job, capture, late, success,
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: next},
	}
	checkSnapshot(t, events, history.Pass, 11, "")
	// A terminal failure followed by a contradictory late success also
	// leaves the independent result of the new Job usable.
	failure := late
	failure.Receipt.Succeeded, failure.Receipt.CaptureID = false, ""
	failed := slices.Insert(slices.Clone(events), 2, failure)
	checkSnapshot(t, failed, history.Pass, 12, "")
	early := slices.Insert(slices.Clone(events), 9, events[10])
	checkSnapshot(t, early, history.Fail, 10, "another attempt")
	events[8], events[9] = success, late
	checkSnapshot(t, events, history.Pass, 11, "")
	events[10].CaptureID = late.Receipt.CaptureID
	checkSnapshot(t, events, history.Fail, 11, "another attempt")
	events[10].CaptureID = ""
	events[4].Attempt.AttemptID = "three"
	events[4].Retry.PreviousID = next.AttemptID
	checkSnapshot(t, events, history.Fail, 11, "already consumed")
	events[4] = retry
	events[4].Retry.PreviousID = "unrelated"
	checkSnapshot(t, events, history.Fail, 11, "already consumed")
	events[4].Retry = upgrade.Retry{DecisionID: "retry-again", PreviousID: next.AttemptID}
	events[4].Attempt = first
	checkSnapshot(t, events, history.Fail, 11, "revives a superseded attempt")
	events[3].Attempt.Target = "C"
	checkSnapshot(t, events, history.Fail, 11, "preserve the accepted source")
}

// U1 keeps the versions fixed. A replacement pool, changed target at the
// same version or superseded execution can otherwise look like a valid retry.
func TestSnapshotRetryPublication(t *testing.T) {
	const (
		otherPool = "replacement-voters"
		otherHash = "image-c"
	)
	first := rollingAttempt()
	first.PoolUID, first.TargetHash = "serving", "image-b"
	next := first
	next.AttemptID = "two"
	job, result, capture := snapshotFacts(next, "S", 1)
	job.Process, result.Process, capture.Process = 2, 2, 2
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: first},
		{Process: 1, Kind: lifecycle.SnapshotRetried, Attempt: next,
			Retry: upgrade.Retry{DecisionID: "retry", PreviousID: first.AttemptID}},
		{Process: 2, Kind: lifecycle.SnapshotAccepted, Attempt: next},
		job, capture, result,
		{Process: 2, Kind: lifecycle.SnapshotData, Data: capture.Data},
		{Process: 2, Kind: lifecycle.SnapshotDisruption, Attempt: next, CaptureID: "S"},
	}
	checkSnapshot(t, events, history.Pass, 8, "")
	for _, tc := range []struct {
		name   string
		edit   func([]snapshotEvent)
		reason string
	}{
		{"retry source", func(e []snapshotEvent) { e[1].Attempt.PoolUID = otherPool }, "preserve the accepted source"},
		{"retry target", func(e []snapshotEvent) { e[1].Attempt.TargetHash = otherHash }, "preserve the accepted source"},
		{"recovered attempt", func(e []snapshotEvent) { e[2].Attempt = first }, "changed without withdrawal"},
		{"Job pool", func(e []snapshotEvent) { e[3].Job.PoolUID = otherPool }, "source voter pool differs"},
		{"Job target", func(e []snapshotEvent) { e[3].Job.TargetHash = otherHash }, "target hash differs"},
		{"missing Job pool", func(e []snapshotEvent) { e[3].Job.PoolUID = "" }, "missing source voter pool"},
		{"missing Job target", func(e []snapshotEvent) { e[3].Job.TargetHash = "" }, "missing target hash"},
		{"submission pool", func(e []snapshotEvent) { e[7].Attempt.PoolUID = otherPool }, "source voter pool differs"},
		{"submission target", func(e []snapshotEvent) { e[7].Attempt.TargetHash = otherHash }, "target hash differs"},
		{"missing submission pool", func(e []snapshotEvent) { e[7].Attempt.PoolUID = "" }, "missing source voter pool"},
		{"retry as authority", func(e []snapshotEvent) { e[7].Attempt.AttemptID = "retry" }, "does not match"},
		{"previous execution", func(e []snapshotEvent) { e[7].Attempt = first }, "does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := slices.Clone(events)
			tc.edit(changed)
			checkSnapshot(t, changed, history.Fail, 8, tc.reason)
		})
	}
	events[3].Kind = lifecycle.SnapshotGap
	checkSnapshot(t, events, history.Inconclusive, 8, "gap")
	events[7].Attempt.PoolUID = ""
	checkSnapshot(t, events, history.Inconclusive, 8, "gap")
	events[7].Attempt.PoolUID = otherPool
	checkSnapshot(t, events, history.Fail, 8, "source voter pool differs")
}

func TestSnapshotFirstDisruption(t *testing.T) {
	a := rollingAttempt()
	job, receipt, capture := snapshotFacts(a, "S", 1)
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a},
		job, capture,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		receipt,
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a},
	}
	checkSnapshot(t, events, history.Pass, 6, "")
	checkSnapshot(t, events[:5], history.Inconclusive, 0, "no disruptive submission")
	early := slices.Insert(slices.Clone(events), 4, events[5])
	f := checkSnapshot(t, early, history.Fail, 5, "no matching snapshot result")
	require.Equal(t, "RecoveryEvidenceCurrent", f.Rule)
	gap := slices.Clone(events)
	gap[4] = snapshotEvent{Process: 1, Kind: lifecycle.SnapshotGap}
	f = checkSnapshot(t, gap, history.Inconclusive, 6, "gap")
	require.Equal(t, "RecoveryEvidenceCurrent", f.Rule)
	gap[5].Attempt.Target = "C"
	f = checkSnapshot(t, gap, history.Fail, 6, "does not match the accepted")
	require.Equal(t, "AcceptedTargetPreserved", f.Rule)

	for _, tc := range []struct {
		name   string
		change func([]snapshotEvent)
		reason string
	}{
		{"installation", func(e []snapshotEvent) { e[5].Attempt.ClusterUID = "replacement" }, "accepted installation"},
		{"source", func(e []snapshotEvent) { e[1].Job.From = "Z" }, "source or target"},
		{"target", func(e []snapshotEvent) { e[1].Job.Target = "C" }, "source or target"},
		{"transition", func(e []snapshotEvent) { e[1].Job.Transition = "queued" }, "another transition"},
		{"attempt", func(e []snapshotEvent) { e[1].Job.AttemptID = "prior" }, "another attempt"},
		{"scheduled", func(e []snapshotEvent) { e[1].Job.PreUpgrade = false }, "not requested for an upgrade"},
		{"receipt origin", func(e []snapshotEvent) { e[4].Receipt.ClusterUID = "other" }, "conflicting snapshot"},
		{"same name different UID", func(e []snapshotEvent) { e[4].Receipt.JobUID = "new" }, "Job UID"},
		{"execution", func(e []snapshotEvent) { e[4].Receipt.ID = "unrelated" }, "conflicting snapshot"},
		{"unknown Job", func(e []snapshotEvent) { e[4].Receipt.JobUID = "" }, "missing snapshot execution"},
		{"Job success only", func(e []snapshotEvent) { e[4].Receipt.CaptureID = "" }, "no successful snapshot"},
		{"other capture", func(e []snapshotEvent) { e[2].CaptureID = "other" }, "missing capture order"},
		{"overlap", func(e []snapshotEvent) { e[2].Data.Pending = true }, "unresolved"},
		{"pending restore", func(e []snapshotEvent) { e[3].Data.Pending = true }, "still change"},
		{"unknown data epoch", func(e []snapshotEvent) { e[3].Data.Epoch = 0 }, "missing current data identity"},
		{"another restore", func(e []snapshotEvent) { e[3].Data.Epoch++ }, "current data"},
		{"new manager", func(e []snapshotEvent) { e[5].Process++ }, "submitting process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := slices.Clone(events)
			tc.change(changed)
			checkSnapshot(t, changed, history.Fail, 6, tc.reason)
		})
	}
}

// Proposed R1 scope. The restore is complete and the request has been
// removed. The same late result has opposite meanings on the two histories.
// The replacement manager must recover both the request and its data binding.
func TestSnapshotAfterRestore(t *testing.T) {
	a := rollingAttempt()
	job, receipt, capture := snapshotFacts(a, "S", 1)
	current := recovery.Data{ClusterUID: a.ClusterUID, Epoch: 2}
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a},
		job, capture,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: current},
		{Process: 2, Kind: lifecycle.SnapshotAccepted, Attempt: a},
		{Process: 2, Kind: lifecycle.SnapshotData, Data: current},
		{Process: 2, Kind: lifecycle.SnapshotJob, Job: job.Job},
		{Process: 2, Kind: lifecycle.SnapshotCaptured, CaptureID: "S", Data: capture.Data},
		{Process: 2, Kind: lifecycle.SnapshotResult, Receipt: receipt.Receipt},
		{Process: 2, Kind: lifecycle.SnapshotDisruption, Attempt: a},
	}
	checkSnapshot(t, events, history.Fail, 10, "does not cover")
	events[5].Data = capture.Data
	checkSnapshot(t, events, history.Fail, 10, "predates a known restore")
	events[5].Data = current
	events[7].Data = current
	checkSnapshot(t, events, history.Fail, 10, "does not cover")
	events[2], events[3] = events[3], events[2]
	events[3].Data = current
	checkSnapshot(t, events, history.Pass, 10, "")
	events[1].Job.Target = "C"
	checkSnapshot(t, events, history.Fail, 10, "conflicting snapshot execution")
	events[1] = job
	for _, i := range []int{4, 5, 6, 7} {
		incomplete := slices.Delete(slices.Clone(events), i, i+1)
		checkSnapshot(t, incomplete, history.Fail, 9, "missing")
	}
}

// R1 keeps the installation and accepted runtime fixed across restore.
// In the first history the restore precedes retry. In the second it
// invalidates a capture made by the retry before its receipt arrives.
func TestSnapshotRetryAfterDataReplacement(t *testing.T) {
	first := rollingAttempt()
	next := first
	next.AttemptID = "after-retry"
	oldJob, oldResult, oldData := snapshotFacts(first, "old", 1)
	newJob, newResult, fresh := snapshotFacts(next, "after-restore", 2)
	restore := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotData, Data: fresh.Data}
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: first},
		oldJob, oldResult, oldData, restore,
		{Process: 1, Kind: lifecycle.SnapshotRetried, Attempt: next,
			Retry: upgrade.Retry{DecisionID: "retry", PreviousID: first.AttemptID}},
		newJob, fresh, newResult,
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: next},
	}
	f := checkSnapshot(t, events, history.Pass, 10, "")
	require.Equal(t, []int{1, 5, 6, 7, 8, 9}, f.Evidence)
	job, result, data := snapshotFacts(next, "before-restore", 1)
	events = slices.Replace(events, 4, 6, events[5], job, data, restore, result)
	f = checkSnapshot(t, events, history.Pass, 13, "")
	require.Equal(t, []int{1, 5, 8, 10, 11, 12}, f.Evidence)
	checkSnapshot(t, slices.Delete(events, 11, 12), history.Fail, 12, "does not cover")
}

// S1 was requested for U before restore. S2 is a scheduled backup after
// restore. S3 alone satisfies both requirements. Try all 720 delivery
// orders and every prefix without using the projections to derive the answer.
func TestSnapshotDeliveryOrders(t *testing.T) {
	a := rollingAttempt()
	j1, r1, c1 := snapshotFacts(a, "S1", 1)
	j2, r2, c2 := snapshotFacts(a, "S2", 2)
	j2.Job.PreUpgrade = false
	j3, r3, c3 := snapshotFacts(a, "S3", 2)
	start := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a},
		{Process: 1, Kind: lifecycle.SnapshotData, Data: c3.Data},
		j1, j2, j3,
	}
	action := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a}
	deliveries := []snapshotEvent{r1, c1, r2, c2, r3, c3}
	orders := 0
	var visit func(int)
	visit = func(n int) {
		prefix := deliveries[:n]
		events := append(slices.Clone(start), prefix...)
		want := history.Fail
		if slices.Contains(prefix, r3) && slices.Contains(prefix, c3) {
			want = history.Pass
		}
		checkSnapshot(t, append(events, action), want, len(events)+1, "")
		if n == len(deliveries) {
			orders++
			named := action
			named.CaptureID = "S1"
			checkSnapshot(t, append(events, named), history.Fail, len(events)+1, "does not cover")
			return
		}
		for i := n; i < len(deliveries); i++ {
			deliveries[n], deliveries[i] = deliveries[i], deliveries[n]
			visit(n + 1)
			deliveries[n], deliveries[i] = deliveries[i], deliveries[n]
		}
	}
	visit(0)
	require.Equal(t, 720, orders)
}

// A proposal can already have a Job and a usable capture. It still cannot
// supply the missing accepted operation at the first disruptive submission.
func TestSnapshotBeforeAcceptance(t *testing.T) {
	a := rollingAttempt()
	job, result, capture := snapshotFacts(a, "S", 1)
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotRequested, Attempt: a},
		job, capture, result,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a, CaptureID: "S"},
	}
	checkSnapshot(t, events, history.Fail, 6, "missing accepted attempt")
	accepted := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a}
	checkSnapshot(t, slices.Insert(slices.Clone(events), 5, accepted), history.Pass, 7, "")
	accepted.Attempt.Target = "C"
	checkSnapshot(t, slices.Insert(slices.Clone(events), 5, accepted), history.Fail, 7, "differs from the proposed")
	withdrawn := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotWithdrawn, Attempt: a}
	checkSnapshot(t, slices.Insert(slices.Clone(events), 5, withdrawn, events[0]), history.Fail, 8, "withdrawn transition")
}

// The first retry deletion can precede acknowledgement. Bind that deletion
// to the plan, old execution and new recovery point, independently of status.
func TestSnapshotBeforeRetryAcknowledgement(t *testing.T) {
	a := rollingAttempt()
	retry := upgrade.Retry{DecisionID: "reset", PreviousID: a.AttemptID}
	job, result, capture := snapshotFacts(a, "S", 1)
	job.Job.ResetRequest = retry.DecisionID
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a}, job, capture, result,
		{Process: 1, Kind: lifecycle.SnapshotResetPlan, Attempt: a, Retry: retry, PodUID: "second"},
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a, Retry: retry, PodUID: "second", CaptureID: "S",
			Delete: lifecycle.PodDeletion{ObservedVersion: "rv", RequiredUID: "second", RequiredVersion: "rv"}},
	}
	checkSnapshot(t, events, history.Pass, 7, "")
	// A second request can arrive while a worker is still running. Its
	// success protects the same failed attempt. The current plan alone
	// identifies which retry may delete a Pod.
	changed := slices.Clone(events)
	changed[1].Job.ResetRequest = "prior"
	checkSnapshot(t, changed, history.Pass, 7, "")
	changed[6].Retry.DecisionID = changed[1].Job.ResetRequest
	checkSnapshot(t, changed, history.Fail, 7, "observed retry plan")
	changed = slices.Clone(events)
	changed[5] = snapshotEvent{Process: 1, Kind: lifecycle.SnapshotGap}
	checkSnapshot(t, changed, history.Inconclusive, 7, "gap")
	changed[6].Delete.RequiredUID = "other-pod"
	checkSnapshot(t, changed, history.Fail, 7, "delete preconditions")
	for _, tc := range []struct {
		reason string
		edit   func([]snapshotEvent)
	}{
		{"pending decision", func(e []snapshotEvent) { e[4].Retry.PreviousID = "superseded-id" }},
		{"observed retry plan", func(e []snapshotEvent) { e[6].Retry.DecisionID = "old" }},
		{"identify the Pod", func(e []snapshotEvent) { e[6].PodUID = "replacement" }},
		{"delete preconditions", func(e []snapshotEvent) { e[6].Delete = lifecycle.PodDeletion{} }},
		{"delete preconditions", func(e []snapshotEvent) { e[6].Delete.RequiredUID = "wrong-target" }},
		{"delete preconditions", func(e []snapshotEvent) { e[6].Delete.RequiredVersion = "earlier" }},
		{"no matching snapshot result", func(e []snapshotEvent) { e[3].Kind = lifecycle.SnapshotNotice }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			changed := slices.Clone(events)
			tc.edit(changed)
			checkSnapshot(t, changed, history.Fail, 7, tc.reason)
		})
	}
}

func TestSnapshotDuplicateRetryPreservesPendingReset(t *testing.T) {
	first := rollingAttempt()
	second := first
	second.AttemptID = "second"
	delivery := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotRetried, Attempt: second,
		Retry: upgrade.Retry{DecisionID: "start-second", PreviousID: first.AttemptID}}
	next := upgrade.Retry{DecisionID: "reset-second", PreviousID: second.AttemptID}
	job, receipt, capture := snapshotFacts(second, "S", 1)
	events := []snapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: first},
		delivery, job, capture, receipt,
		{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data},
		{Process: 1, Kind: lifecycle.SnapshotResetPlan, Attempt: second, Retry: next, PodUID: "pod"},
		delivery,
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: second, CaptureID: "S"},
	}
	checkSnapshot(t, events, history.Fail, 9, "observed retry plan")
	events[2].Job.ResetRequest = next.DecisionID
	events[8].Retry, events[8].PodUID = next, "pod"
	events[8].Delete = lifecycle.PodDeletion{ObservedVersion: "rv", RequiredUID: "pod", RequiredVersion: "rv"}
	checkSnapshot(t, events, history.Pass, 9, "")
}

func TestSnapshotHistoricalEvidence(t *testing.T) {
	a := rollingAttempt()
	b := a
	b.AttemptID = "after-retry"
	accepted := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a}
	job, receipt, capture := snapshotFacts(a, "S", 1)
	data := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data}
	release := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a, CaptureID: "S"}
	fresh := []snapshotEvent{accepted, job, receipt, capture, data, release}
	t.Run("receipt identity", func(t *testing.T) {
		// Redelivery and an independent Job are harmless. Two Jobs claiming
		// one capture or one Job claiming two captures are contradictory.
		otherJob, otherReceipt, _ := snapshotFacts(a, "T", 1)
		events := slices.Insert(slices.Clone(fresh), 5, receipt, otherJob, otherReceipt)
		checkSnapshot(t, events, history.Pass, 9, "")
		events[7].Receipt.CaptureID = receipt.Receipt.CaptureID
		checkSnapshot(t, events, history.Fail, 9, "conflicting results")
		events[7] = otherReceipt
		events[7].Receipt.Execution = receipt.Receipt.Execution
		checkSnapshot(t, events, history.Fail, 9, "conflicting results")
	})
	_, _, other := snapshotFacts(a, "newer", 2)
	checkSnapshot(t, slices.Insert(slices.Clone(fresh), 5, other), history.Fail, 7, "predates")
	other.Data.ClusterUID = "another-installation"
	checkSnapshot(t, slices.Insert(slices.Clone(fresh), 5, other), history.Pass, 7, "")
	unresolved := release
	unresolved.CaptureID = ""
	unresolved.SelectionRequired = true
	checkSnapshot(t, append(slices.Clone(fresh[:5]), unresolved), history.Fail, 6, "no verified capture")
	for i := range fresh {
		fresh[i].Process = 2
	}
	gap := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotGap}
	checkSnapshot(t, append([]snapshotEvent{accepted, gap}, fresh...), history.Inconclusive, 8, "gap")

	// The stored retry outcome still matters after restarting the manager.
	job, receipt, capture = snapshotFacts(b, "T", 1)
	old := upgrade.Retry{DecisionID: "used", PreviousID: a.AttemptID}
	next := upgrade.Retry{DecisionID: old.DecisionID, PreviousID: b.AttemptID}
	job.Job.ResetRequest = next.DecisionID
	reset := []snapshotEvent{
		accepted, {Process: 1, Kind: lifecycle.SnapshotRetried, Attempt: b, Retry: old},
		{Process: 2, Kind: lifecycle.SnapshotAccepted, Attempt: b}, job, receipt, capture, data,
		{Process: 2, Kind: lifecycle.SnapshotResetPlan, Attempt: b, PodUID: "second", Retry: next},
		{Process: 2, Kind: lifecycle.SnapshotDisruption, Attempt: b, PodUID: "second", Retry: next, CaptureID: "T",
			Delete: lifecycle.PodDeletion{ObservedVersion: "live", RequiredUID: "second", RequiredVersion: "live"}},
	}
	for i := 2; i < len(reset); i++ {
		reset[i].Process = 2
	}
	checkSnapshot(t, reset, history.Fail, 9, "already consumed")
	reset[3].Job.ResetRequest = "retry-anew"
	reset[7].Retry.DecisionID = reset[3].Job.ResetRequest
	reset[8].Retry.DecisionID = reset[3].Job.ResetRequest
	checkSnapshot(t, reset, history.Pass, 9, "")
}

func TestSnapshotIntentAndIncompleteScope(t *testing.T) {
	a := rollingAttempt()
	job, receipt, capture := snapshotFacts(a, "selected", 1)
	proposal := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotRequested, Attempt: a}
	prior := proposal
	prior.Attempt.Transition, prior.Attempt.AttemptID, prior.Attempt.Target = "older", "before", "C"
	accepted := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a}
	data := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotData, Data: capture.Data}
	action := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a, CaptureID: "selected"}
	// The prior proposal did not authorize any work. A new generation
	// can supersede it. A committed target still needs a transition.
	events := []snapshotEvent{prior, proposal, accepted, job, receipt, capture, data, action}
	checkSnapshot(t, events, history.Pass, 8, "")
	checkSnapshot(t, slices.Insert(slices.Clone(events), 2, prior), history.Fail, 9, "withdrawn transition")
	checkSnapshot(t, slices.Insert(slices.Clone(events[1:]), 2, prior), history.Fail, 8, "accepted transition")
	for _, missing := range []snapshotEvent{capture, data} {
		missing.Data = recovery.Data{Epoch: 2, Pending: true}
		checkSnapshot(t, slices.Insert(slices.Clone(events), 7, missing), history.Inconclusive, 9, "gap")
		missing.Data.ClusterUID = "different-installation"
		checkSnapshot(t, slices.Insert(slices.Clone(events), 7, missing), history.Pass, 9, "")
	}
	raw, err := json.Marshal(lifecycle.SnapshotTrace{Version: lifecycle.SnapshotVersion, Events: events})
	require.NoError(t, err)
	missing := bytes.Replace(raw, []byte(`,"Pending":false`), nil, 1)
	require.NotEqual(t, raw, missing)
	_, err = lifecycle.DecodeSnapshot(missing)
	require.ErrorContains(t, err, "missing restore state")
}
