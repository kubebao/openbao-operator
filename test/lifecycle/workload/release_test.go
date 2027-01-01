package workload

import (
	"slices"
	"testing"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

const published = "new"

func publicationRead(partition int32) history.Event {
	pods := []history.Pod{
		{Name: "bao-0", UID: "a", Revision: "old", Ready: true},
		{Name: "bao-1", UID: "b", Revision: "old", Ready: true},
		{Name: "bao-2", UID: "c", Revision: "old", Ready: true},
	}
	for i := int(partition); i < len(pods); i++ {
		pods[i].UID += "-new"
		pods[i].Revision = published
	}
	return history.Event{Kind: history.Observed, View: history.View{
		Partition: partition, Pods: pods, SetGeneration: 1, ObservedGeneration: 1,
	}}
}

func step(kind history.Kind, from int32, cause int) history.Event {
	e := history.Event{Kind: kind, Cause: cause, Release: history.Release{From: from, To: from - 1}}
	if kind != history.Attempted {
		e.Actor = history.API
	}
	return e
}

func check(t *testing.T, want history.Verdict, events ...history.Event) history.Finding {
	t.Helper()
	var trace history.Trace
	process := 1
	for _, e := range events {
		if e.Kind == history.Restarted {
			process++
		}
		e.Process = process
		if e.Actor == "" {
			e.Actor = history.Lifecycle
		}
		if e.Subject == (history.Subject{}) {
			e.Subject = history.Subject{ClusterUID: "cluster", SetUID: "set", Revision: published}
		}
		trace.Record(e)
	}
	if err := trace.Validate(); err != nil {
		t.Fatal(err)
	}
	i := len(events) - 1
	got := CheckRelease(trace.Events[:i], trace.Events[i])
	if got.Verdict != want || got.Attempt != i+1 || got.Rule != "VoterReleaseMatchesPublication" ||
		(want != history.Pass && got.Reason == "") {
		t.Fatalf("want %s at attempt %d, got %+v", want, i+1, got)
	}
	return got
}

func TestReleaseThroughLostReplyAndRestart(t *testing.T) {
	events := []history.Event{
		publicationRead(3), step(history.Attempted, 3, 0), step(history.Committed, 3, 2),
		step(history.Lost, 3, 3), {Kind: history.Restarted},
		publicationRead(2), step(history.Attempted, 2, 0), step(history.Committed, 2, 7),
		publicationRead(1), step(history.Attempted, 1, 0),
	}
	for _, tc := range []struct {
		id       int
		evidence []int
	}{
		{2, []int{1}},
		{7, []int{1, 3, 6}},
		{10, []int{1, 3, 8, 9}},
	} {
		got := check(t, history.Pass, events[:tc.id]...)
		if !slices.Equal(got.Evidence, tc.evidence) {
			t.Errorf("attempt %d cites %v, want %v", tc.id, got.Evidence, tc.evidence)
		}
	}
	events[8].View.Pods[2].UID = "c"
	check(t, history.Fail, events...)
}

func TestReleaseRequiresOriginalAndReturningPods(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*history.Event)
	}{
		{"unconfirmed partition", func(e *history.Event) { e.View.Partition = 3 }},
		{"missing voter", func(e *history.Event) { e.View.Pods = e.View.Pods[:2] }},
		{"protected replacement", func(e *history.Event) { e.View.Pods[0].UID = "replacement" }},
		{"premature adoption", func(e *history.Event) { e.View.Pods[1].Revision = published }},
		{"same name and old UID", func(e *history.Event) { e.View.Pods[2].UID = "c" }},
		{"duplicate UID", func(e *history.Event) { e.View.Pods[2].UID = "b" }},
		{"renamed voter", func(e *history.Event) { e.View.Pods[2].Name = "another" }},
		{"different revision", func(e *history.Event) { e.View.Pods[2].Revision = "other" }},
		{"unready voter", func(e *history.Event) { e.View.Pods[2].Ready = false }},
		{"Health read", func(e *history.Event) { e.Actor = history.Health }},
		{"different cluster", func(e *history.Event) { e.Subject.ClusterUID = "other" }},
		{"recreated StatefulSet", func(e *history.Event) { e.Subject.SetUID = "another" }},
		{"other publication", func(e *history.Event) { e.Subject.Revision = "later" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := publicationRead(2)
			read.Subject = history.Subject{ClusterUID: "cluster", SetUID: "set", Revision: published}
			tc.change(&read)
			check(t, history.Fail, publicationRead(3), step(history.Attempted, 3, 0),
				step(history.Committed, 3, 2), read, step(history.Attempted, 2, 0))
		})
	}
}

func TestReleaseRequiresResolvedWriteAndNewRead(t *testing.T) {
	locked, attempt := publicationRead(3), step(history.Attempted, 3, 0)
	rejected, committed := step(history.Rejected, 3, 2), step(history.Committed, 3, 2)
	next := step(history.Attempted, 2, 0)
	check(t, history.Fail, locked, attempt, locked, attempt)
	check(t, history.Fail, locked, attempt, rejected, attempt)
	check(t, history.Pass, locked, attempt, rejected, locked, attempt)
	check(t, history.Fail, locked, attempt, rejected, publicationRead(2), next)
	check(t, history.Fail, locked, attempt, committed, next)
	check(t, history.Fail, locked, attempt, committed, locked, attempt)
	check(t, history.Fail, locked, history.Event{Kind: history.Restarted}, attempt)
	check(t, history.Pass, locked, history.Event{Kind: history.Restarted}, locked, attempt)
}

func TestReleaseUsesObservedStatefulSetGeneration(t *testing.T) {
	for _, tc := range []struct {
		name          string
		set, observed int64
		want          history.Verdict
	}{
		{"missing generations", 0, 0, history.Fail},
		{"current", 8, 8, history.Pass},
		{"stale", 8, 7, history.Fail},
		{"future", 8, 9, history.Fail},
		{"missing status generation", 8, 0, history.Fail},
		{"missing set generation", 0, 8, history.Fail},
		{"negative generations", -1, -1, history.Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locked, current := publicationRead(3), publicationRead(2)
			current.View.SetGeneration, current.View.ObservedGeneration = tc.set, tc.observed
			check(t, tc.want, locked, step(history.Attempted, 3, 0), step(history.Committed, 3, 2),
				current, step(history.Attempted, 2, 0))
			locked.View.SetGeneration, locked.View.ObservedGeneration = tc.set, tc.observed
			check(t, tc.want, locked, step(history.Attempted, 3, 0))
		})
	}
}

func TestLockedPublication(t *testing.T) {
	attempt := step(history.Attempted, 3, 0)
	check(t, history.Fail, publicationRead(2), attempt)
	locked := publicationRead(3)
	changed := publicationRead(3)
	changed.Subject = history.Subject{ClusterUID: "cluster", SetUID: "set", Revision: "later"}
	check(t, history.Fail, locked, changed, attempt)
	changed.Subject.ClusterUID = "unrelated"
	check(t, history.Pass, locked, changed, attempt)
	locked.View.Pods[1].Revision = published
	check(t, history.Fail, locked, attempt)
	locked = publicationRead(3)
	locked.View.Pods[1].Ready = false
	check(t, history.Fail, locked, attempt)
}

func TestGapDoesNotExcuseForbiddenRelease(t *testing.T) {
	locked, attempt := publicationRead(3), step(history.Attempted, 3, 0)
	gap := history.Event{Kind: history.Gap}
	check(t, history.Inconclusive, locked, gap, attempt)
	check(t, history.Inconclusive, gap, attempt, step(history.Committed, 3, 2),
		publicationRead(2), step(history.Attempted, 2, 0))
	unready := publicationRead(2)
	unready.View.Pods[2].Ready = false
	check(t, history.Fail, gap, attempt, step(history.Committed, 3, 2), unready, step(history.Attempted, 2, 0))
	check(t, history.Pass, locked, gap, locked, attempt)
	check(t, history.Fail, locked, gap, step(history.Attempted, 2, 0))
	skip := attempt
	skip.Release.To = 1
	check(t, history.Fail, locked, gap, skip)
	gap.Actor = history.Health
	check(t, history.Pass, locked, gap, attempt)
	locked.View.Pods[2].UID = "a"
	check(t, history.Fail, locked, attempt)
}

func TestSupersededVoterCannotReturn(t *testing.T) {
	original, first, later := publicationRead(3), publicationRead(2), publicationRead(2)
	later.View.Pods[2].UID = "replacement-two"
	commit := step(history.Committed, 3, 2)
	next := step(history.Attempted, 2, 0)
	check(t, history.Pass, original, step(history.Attempted, 3, 0), commit, first, later, next)
	got := check(t, history.Fail, original, step(history.Attempted, 3, 0), commit, first, later,
		history.Event{Kind: history.Restarted}, first, next)
	if !slices.Contains(got.Evidence, 5) {
		t.Fatalf("missing superseding observation: %+v", got)
	}
	other := later
	other.Subject.ClusterUID = "other-cluster"
	check(t, history.Pass, original, step(history.Attempted, 3, 0), commit, first, other, first, next)
	incomplete := later
	incomplete.Subject.ClusterUID = "cluster"
	check(t, history.Inconclusive, original, step(history.Attempted, 3, 0), commit, first, incomplete, next)
}
