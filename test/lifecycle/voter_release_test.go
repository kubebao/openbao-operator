package lifecycle_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

// These examples are independent of the simulator. The same final state can
// follow both a safe sequence and an attempted release without evidence.
func exampleTrace(disturbance string) history.Trace {
	var trace history.Trace
	subject := history.Subject{ClusterUID: "one", SetUID: "set", Revision: "new"}
	e := history.Event{Process: 1, Actor: history.Lifecycle, Subject: subject}
	view := history.View{Partition: 3, SetGeneration: 1, ObservedGeneration: 1}
	sample := history.Sample{Authenticated: true, Leader: "bao-0", Configuration: 7, Term: 3}
	for i := range 3 {
		name := fmt.Sprintf("bao-%d", i)
		view.Pods = append(view.Pods, history.Pod{Name: name, UID: name + "-old", Revision: "old", Ready: true})
		sample.Voters = append(sample.Voters, history.Peer{
			Name: name, PodUID: name + "-old", Healthy: true, Index: 100, Contact: time.Millisecond,
		})
	}
	for from := int32(3); from > 0; from-- {
		e.Kind, e.View = history.Observed, view
		trace.Record(e)
		e.View = history.View{}
		e.Kind, e.Sample = history.Sampled, sample
		trace.Record(e)
		for i := range sample.Voters {
			sample.Voters[i].Index++
		}
		second := e
		second.Sample.Voters = slices.Clone(sample.Voters)
		if from == 2 {
			switch disturbance {
			case "lag":
				second.Sample.Voters[2].Index = 95
			case "gap":
				second.Kind = history.Gap
				second.Sample = history.Sample{}
			case "old Pod":
				second.Sample.Voters[2].PodUID = "bao-2-old"
			}
		}
		trace.Record(second)
		e.Sample = history.Sample{}
		e.Kind = history.Attempted
		e.Release = history.Release{From: from, To: from - 1}
		attempt := trace.Record(e)
		effect := history.Event{Actor: history.API, Process: e.Process, Kind: history.Committed,
			Cause: attempt, Subject: subject, Release: e.Release}
		commit := trace.Record(effect)
		if from == 3 {
			effect.Kind, effect.Cause = history.Lost, commit
			trace.Record(effect)
			e.Process++
			trace.Record(history.Event{Actor: history.Lifecycle, Process: e.Process, Kind: history.Restarted})
		}
		e.Release = history.Release{}
		view.Partition--
		pod := &view.Pods[from-1]
		pod.Revision, pod.UID = "new", pod.Name+"-new"
		sample.Voters[from-1].PodUID = pod.UID
	}
	e.Kind, e.View = history.Observed, view
	trace.Record(e)
	return trace
}

func TestReleaseExamples(t *testing.T) {
	for _, tc := range []struct {
		name string
		want history.Verdict
	}{
		{"", history.Pass}, {"lag", history.Fail}, {"old Pod", history.Fail}, {"gap", history.Inconclusive},
	} {
		t.Run("restart/"+tc.name, func(t *testing.T) {
			trace := exampleTrace(tc.name)
			encoded, err := json.Marshal(trace)
			require.NoError(t, err)
			copy, err := history.Decode(encoded)
			require.NoError(t, err)
			findings, err := lifecycle.CheckReleases(copy)
			require.NoError(t, err)
			require.Len(t, findings, 6)
			require.Equal(t, tc.want, lifecycle.Verdict(findings), "%+v", findings)
			if tc.want != history.Pass {
				require.Equal(t, history.Pass, lifecycle.Verdict(findings[:2]))
				require.Equal(t, tc.want, findings[3].Verdict, "%+v", findings)
				require.Equal(t, 11, findings[3].Attempt)
				require.Equal(t, "VoterCaughtUpBeforeNextRelease", findings[3].Rule)
			}
		})
	}
}

func TestReleaseRequiresOrdinalPodOrder(t *testing.T) {
	trace := exampleTrace("")
	trace.Events = trace.Events[:4]
	first, last := trace.Events[1].Sample.Voters, trace.Events[2].Sample.Voters
	// Raft members can arrive in any order. The departing Pod is bao-2.
	slices.Reverse(last)
	check := func(wantWorkload, wantMembership history.Verdict) {
		t.Helper()
		got, err := lifecycle.CheckReleases(trace)
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.Equal(t, wantWorkload, got[0].Verdict, "%+v", got)
		require.Equal(t, wantMembership, got[1].Verdict, "%+v", got)
	}
	check(history.Pass, history.Pass)
	last[1] = first[1] // bao-1 did not advance.
	check(history.Pass, history.Fail)
	pods := trace.Events[0].View.Pods
	pods[1], pods[2] = pods[2], pods[1]
	check(history.Fail, history.Fail)
}

func TestReleaseVerdictNeedsEvidence(t *testing.T) {
	require.Equal(t, history.Inconclusive, lifecycle.Verdict(nil))
	mixed := []history.Finding{{Verdict: history.Inconclusive}, {Verdict: history.Fail}}
	require.Equal(t, history.Fail, lifecycle.Verdict(mixed))
}

func TestPublicationConfirmation(t *testing.T) {
	trace := exampleTrace("")
	confirmed, first, last, attempt := trace.Events[0], trace.Events[1], trace.Events[2], trace.Events[3]
	confirmed.View.SetGeneration, confirmed.View.ObservedGeneration = 8, 8
	stale := confirmed
	stale.View.ObservedGeneration = 7
	gap := history.Event{Process: 1, Actor: history.Lifecycle, Kind: history.Gap}
	check := func(want history.Verdict, events ...history.Event) {
		t.Helper()
		var h history.Trace
		for _, e := range events {
			h.Record(e)
		}
		got, err := lifecycle.CheckReleases(h)
		require.NoError(t, err)
		require.Equal(t, want, lifecycle.Verdict(got), "%+v", got)
	}
	check(history.Pass, stale, confirmed, first, last, attempt)
	check(history.Fail, stale, first, last, confirmed, attempt)
	check(history.Fail, confirmed, first, stale, confirmed, last, attempt)
	check(history.Inconclusive, confirmed, first, last, gap, attempt)
	gap.Subject.ClusterUID = "another-cluster"
	check(history.Pass, confirmed, first, last, gap, attempt)
	// An incomplete publication can still identify a newer generation of this set.
	newer := confirmed
	newer.Subject.Revision = ""
	newer.View.SetGeneration, newer.View.ObservedGeneration = 9, 9
	check(history.Fail, newer, confirmed, first, last, attempt)
	current := newer
	current.Subject = confirmed.Subject
	check(history.Pass, newer, current, first, last, attempt)
	newer.Actor = history.Health
	check(history.Pass, newer, confirmed, first, last, attempt)
	newer.Actor, newer.Subject.SetUID = history.Lifecycle, ""
	check(history.Pass, newer, confirmed, first, last, attempt)

	// A manager restart cannot lower the highest known generation for this UID.
	trace.Events[0] = confirmed
	trace.Events[7].View.SetGeneration, trace.Events[7].View.ObservedGeneration = 7, 7
	check(history.Fail, trace.Events[:11]...)
}
