package membership

import (
	"slices"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

func readings(from int32) (view, first, last, attempt history.Event) {
	pods := []history.Pod{
		{Name: "bao-0", UID: "a", Revision: "old", Ready: true},
		{Name: "bao-1", UID: "b", Revision: "old", Ready: true},
		{Name: "bao-2", UID: "c", Revision: "old", Ready: true},
	}
	for i := int(from); i < len(pods); i++ {
		pods[i].UID += "-new"
		pods[i].Revision = "new"
	}
	view = history.Event{Kind: history.Observed, View: history.View{
		Partition: from, Pods: pods, SetGeneration: 1, ObservedGeneration: 1,
	}}
	sample := func(age time.Duration) history.Event {
		s := history.Sample{Authenticated: true, Leader: "bao-0", Term: 5, Configuration: 7}
		for _, pod := range pods {
			s.Voters = append(s.Voters, history.Peer{
				Name: pod.Name, PodUID: pod.UID, Index: 100, Contact: age, Healthy: true,
			})
		}
		return history.Event{Kind: history.Sampled, Sample: s}
	}
	attempt = history.Event{Kind: history.Attempted, Release: history.Release{From: from, To: from - 1}}
	return view, sample(4 * time.Millisecond), sample(time.Millisecond), attempt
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
			e.Subject = history.Subject{ClusterUID: "cluster", SetUID: "set", Revision: "new"}
		}
		trace.Record(e)
	}
	if err := trace.Validate(); err != nil {
		t.Fatal(err)
	}
	i := len(events) - 1
	got := CheckRelease(trace.Events[:i], trace.Events[i])
	if got.Verdict != want || got.Attempt != i+1 || got.Rule != "VoterCaughtUpBeforeNextRelease" ||
		(want != history.Pass && got.Reason == "") {
		t.Fatalf("want %s at attempt %d, got %+v", want, i+1, got)
	}
	return got
}

func TestEachReleaseChecksRemainingFollowers(t *testing.T) {
	for _, from := range []int32{3, 2, 1} {
		view, first, last, attempt := readings(from)
		// The leader can advance while followers reach its prior index.
		last.Sample.Voters[0].Index++
		slices.Reverse(last.Sample.Voters)
		got := check(t, history.Pass, view, first, view, last, attempt)
		if !slices.Equal(got.Evidence, []int{2, 3, 4}) {
			t.Errorf("release from %d cites %v", from, got.Evidence)
		}
		check(t, history.Fail, view, first, first, attempt)
	}
	view, first, last, attempt := readings(2)
	last.Sample.Voters[1].Contact = first.Sample.Voters[1].Contact // target leaves
	check(t, history.Pass, view, first, last, attempt)
	last.Sample.Voters[2].Contact = first.Sample.Voters[2].Contact
	check(t, history.Fail, view, first, last, attempt)
	last.Sample.Voters[2].Index++
	check(t, history.Pass, view, first, last, attempt)

	// Releasing the leader leaves both followers responsible for catch-up.
	view, first, last, attempt = readings(1)
	for _, i := range []int{1, 2} {
		last.Sample.Voters[i].Contact = first.Sample.Voters[i].Contact
		check(t, history.Fail, view, first, last, attempt)
		last.Sample.Voters[i].Contact = time.Millisecond
	}
}

func TestInvalidRaftEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*history.Sample)
	}{
		{"unauthenticated", func(s *history.Sample) { s.Authenticated = false }},
		{"new term", func(s *history.Sample) { s.Term++ }},
		{"new configuration", func(s *history.Sample) { s.Configuration++ }},
		{"new leader", func(s *history.Sample) { s.Leader = "bao-1" }},
		{"unknown leader", func(s *history.Sample) { s.Leader = "other" }},
		{"leader regressed", func(s *history.Sample) { s.Voters[0].Index-- }},
		{"missing voter", func(s *history.Sample) { s.Voters = s.Voters[:2] }},
		{"duplicate member", func(s *history.Sample) { s.Voters[1] = s.Voters[2] }},
		{"same name previous Pod", func(s *history.Sample) { s.Voters[2].PodUID = "c" }},
		{"other member", func(s *history.Sample) { s.Voters[2].Name = "another" }},
		{"unhealthy voter", func(s *history.Sample) { s.Voters[2].Healthy = false }},
		{"aging contact", func(s *history.Sample) { s.Voters[2].Contact = 5 * time.Millisecond }},
		{"negative contact", func(s *history.Sample) { s.Voters[2].Contact = -1 }},
		{"Ready but lagging", func(s *history.Sample) { s.Voters[2].Index-- }},
		{"leader alone advances", func(s *history.Sample) {
			s.Voters[0].Index++
			s.Voters[2].Contact = 4 * time.Millisecond
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view, first, last, attempt := readings(2)
			tc.change(&last.Sample)
			check(t, history.Fail, view, first, last, attempt)
		})
	}
}

func TestRecoveredReferenceStillNeedsFreshProgress(t *testing.T) {
	view, first, last, attempt := readings(2)
	restart := history.Event{Kind: history.Restarted}
	readback := view
	readback.View.RecoveredSample = 2
	got := check(t, history.Pass, view, first, restart, readback, last, view, attempt)
	if !slices.Equal(got.Evidence, []int{2, 4, 5, 6}) {
		t.Errorf("missing reference, read-back or current evidence: %v", got.Evidence)
	}
	check(t, history.Fail, view, first, last, restart, readback, attempt)
	check(t, history.Fail, view, first, restart, readback, first, attempt)
	check(t, history.Fail, view, first, restart, last, readback, attempt)
	check(t, history.Fail, view, first, restart, readback, last, restart, view, attempt)
	other := readback
	other.View.Pods = slices.Clone(view.View.Pods)
	other.View.Pods[2].UID = "replacement"
	check(t, history.Fail, view, first, restart, other, last, attempt)
	next := last
	next.Sample.Term++
	check(t, history.Fail, view, first, restart, readback, next, attempt)
	wrong := readback
	wrong.View.RecoveredSample = 3
	check(t, history.Fail, view, first, first, restart, wrong, last, attempt)
	late := maxAge + time.Nanosecond
	restart.At, readback.At, last.At, attempt.At = late, late, late, late
	check(t, history.Fail, view, first, restart, readback, last, attempt)
}

func TestRequireCurrentReadings(t *testing.T) {
	view, first, last, attempt := readings(2)
	check(t, history.Fail, view, attempt)
	check(t, history.Fail, view, last, attempt)
	check(t, history.Pass, view, first, last, last, attempt)
	stale := first
	stale.Sample.Authenticated = false
	check(t, history.Fail, view, stale, last, attempt)
	stale = first
	stale.Actor = history.Health
	check(t, history.Fail, view, stale, last, attempt)
	stale = first
	stale.Subject = history.Subject{ClusterUID: "cluster", SetUID: "other", Revision: "new"}
	check(t, history.Fail, view, stale, last, attempt)
	restart := history.Event{Kind: history.Restarted}
	check(t, history.Inconclusive, view, first, restart, view, last, attempt)
	check(t, history.Fail, view, first, restart, view, first, attempt)
	check(t, history.Pass, view, first, restart, view, first, last, attempt)
}

func TestRejectedReleaseNeedsNewReadAgainstOriginalReference(t *testing.T) {
	view, first, last, attempt := readings(2)
	last.Sample.Voters[0].Index++
	rejected := history.Event{Actor: history.API, Kind: history.Rejected, Cause: 4, Release: attempt.Release}
	check(t, history.Fail, view, first, last, attempt, rejected, view, attempt)
	check(t, history.Fail, view, first, last, attempt, rejected, last, view, attempt)
	health := last
	health.Actor = history.Health
	check(t, history.Fail, view, first, last, attempt, rejected, view, health, attempt)
	// No Pod left. A new read can confirm the same heartbeat and the
	// original leader index even though the leader has since advanced.
	check(t, history.Pass, view, first, last, attempt, rejected, view, last, attempt)
	unchanged := raftRead(101, 100, 4*time.Millisecond)
	check(t, history.Fail, view, first, last, attempt, rejected, view, unchanged, attempt)
	fresh := raftRead(101, 101, time.Millisecond)
	check(t, history.Pass, view, first, last, attempt, rejected, view, fresh, attempt)
	fresh.Sample.Term++
	check(t, history.Fail, view, first, last, attempt, rejected, view, fresh, attempt)
	check(t, history.Pass, view, first, last, attempt, rejected, view, unchanged, last, attempt)
	retryView, repeated, retry := view, last, attempt
	retry.At = time.Minute + time.Nanosecond
	retryView.At, repeated.At = retry.At, retry.At
	check(t, history.Fail, view, first, last, attempt, rejected, retryView, repeated, retry)
}

// For the 2 -> 1 release, bao-0 leads, bao-1 leaves and bao-2 must catch up.
func raftRead(leader, follower uint64, contact time.Duration) history.Event {
	_, event, _, _ := readings(2)
	event.Sample.Voters[0].Index = leader
	event.Sample.Voters[1].Index = leader
	event.Sample.Voters[2].Index = follower
	event.Sample.Voters[2].Contact = contact
	return event
}

func TestRetainFirstLeaderAndFollowerPositions(t *testing.T) {
	view, _, _, attempt := readings(2)
	first := raftRead(2000, 2000, time.Millisecond)
	aging := raftRead(2001, 2000, 4*time.Millisecond)
	heartbeat := raftRead(2001, 2000, 2*time.Millisecond)
	check(t, history.Fail, view, first, aging, aging, attempt)
	got := check(t, history.Pass, view, first, aging, aging, heartbeat, attempt)
	for _, id := range []int{2, 3, 5} {
		if !slices.Contains(got.Evidence, id) {
			t.Errorf("missing reference, contact bound or final sample %d in %v", id, got.Evidence)
		}
	}
	check(t, history.Pass, view, first, aging, heartbeat, raftRead(2001, 2000, 3*time.Millisecond), attempt)

	// An advanced follower can still demonstrate progress when its index
	// is unchanged on the next read. It must reach the first leader index.
	behind := raftRead(2000, 1998, time.Millisecond)
	partial := raftRead(2001, 1999, time.Millisecond)
	caughtUp := raftRead(2001, 2000, time.Millisecond)
	check(t, history.Fail, view, behind, partial, attempt)
	check(t, history.Pass, view, behind, partial, caughtUp, caughtUp, attempt)
}

func TestContactBoundsBelongToEachFollower(t *testing.T) {
	view, first, last, attempt := readings(1)
	_, aging, _, _ := readings(1)
	aging.Sample.Voters[1].Contact = 8 * time.Millisecond
	last.Sample.Voters[1].Contact = 6 * time.Millisecond
	last.Sample.Voters[2].Contact = 5 * time.Millisecond
	check(t, history.Fail, view, first, aging, last, attempt)
	last.Sample.Voters[2].Contact = 3 * time.Millisecond
	check(t, history.Pass, view, first, aging, last, attempt)
}

func TestDefaultRaftHealthBounds(t *testing.T) {
	view, _, _, attempt := readings(2)
	first := raftRead(2000, 2000, time.Millisecond)
	atLimit := raftRead(3001, 2001, 10*time.Second)
	check(t, history.Pass, view, first, atLimit, attempt)
	check(t, history.Fail, view, first, raftRead(3002, 2001, time.Millisecond), attempt)
	check(t, history.Fail, view, first, raftRead(2001, 2001, 11*time.Second), attempt)
	check(t, history.Pass, view, first, raftRead(2000, 2001, time.Millisecond), attempt)
	departing := raftRead(2001, 2001, time.Millisecond)
	departing.Sample.Voters[1].Contact = 11 * time.Second
	departing.Sample.Voters[1].Index = 1
	check(t, history.Pass, view, first, departing, attempt)

	// Only healthy readings can establish a reference or a contact bound.
	last := raftRead(2001, 2000, 2*time.Millisecond)
	for _, bad := range []history.Event{
		raftRead(2000, 2000, 11*time.Second),
		raftRead(2000, 999, 4*time.Millisecond),
	} {
		check(t, history.Fail, view, bad, last, attempt)
		check(t, history.Fail, view, first, bad, last, attempt)
		check(t, history.Fail, view, first, bad, atLimit, attempt)
		check(t, history.Pass, view, bad, last, raftRead(2001, 2001, 2*time.Millisecond), attempt)
	}
}

func TestObservationLifetimeAtAttempt(t *testing.T) {
	view, first, last, attempt := readings(2)
	_, aging, _, _ := readings(2)
	aging.At = 30 * time.Second
	aging.Sample.Voters[2].Contact = 6 * time.Millisecond
	last.At = time.Minute
	attempt.At = time.Minute
	check(t, history.Pass, view, first, aging, last, attempt)
	attempt.At++
	check(t, history.Fail, view, first, aging, last, attempt)
	// After expiry, the next reading starts a new observation period.
	aging.At, last.At = attempt.At, attempt.At
	check(t, history.Fail, view, first, last, attempt)
	check(t, history.Pass, view, first, aging, last, attempt)
}

func TestPairCannotSpanPodReplacement(t *testing.T) {
	view, first, last, attempt := readings(2)
	replaced, renewed, fresh, _ := readings(2)
	const replacement = "third"
	replaced.View.Pods[2].UID = replacement
	renewed.Sample.Voters[2].PodUID = replacement
	fresh.Sample.Voters[2].PodUID = replacement
	check(t, history.Fail, view, first, last, replaced, attempt)
	check(t, history.Fail, view, first, replaced, fresh, attempt)
	check(t, history.Fail, replaced, first, fresh, attempt)
	check(t, history.Pass, view, first, replaced, renewed, fresh, attempt)
}

func TestProgressMustReachPriorLeaderIndex(t *testing.T) {
	view, first, last, attempt := readings(2)
	first.Sample.Voters[2].Index = 80
	last.Sample.Voters[2].Index = 99
	check(t, history.Fail, view, first, last, attempt)
	last.Sample.Voters[2].Index = 100
	check(t, history.Pass, view, first, last, attempt)
	changed := view
	changed.Subject = history.Subject{ClusterUID: "cluster", SetUID: "set", Revision: "next"}
	check(t, history.Fail, view, first, changed, view, last, attempt)
	changed.Subject.ClusterUID = "unrelated"
	check(t, history.Pass, view, first, changed, last, attempt)
}

func TestMaterialCaptureGap(t *testing.T) {
	view, first, last, attempt := readings(2)
	gap := history.Event{Kind: history.Gap}
	check(t, history.Inconclusive, gap, last, attempt)
	bad := last
	bad.Sample.Authenticated = false
	check(t, history.Fail, gap, bad, attempt)
	check(t, history.Inconclusive, view, gap, attempt)
	check(t, history.Inconclusive, view, first, gap, last, attempt)
	check(t, history.Inconclusive, view, first, last, gap, attempt)
	check(t, history.Pass, view, gap, first, last, attempt)
	check(t, history.Fail, view, gap, first, first, attempt)
	last.Sample.Voters[2].PodUID = "c"
	check(t, history.Fail, view, gap, last, attempt)
	gap.Actor = history.Health
	check(t, history.Fail, view, gap, attempt)
}

func TestAuthenticatedAuthorityCannotRegress(t *testing.T) {
	view, first, last, attempt := readings(3)
	restart := history.Event{Kind: history.Restarted}
	for _, field := range []string{"term", "configuration"} {
		t.Run(field, func(t *testing.T) {
			newer, fresh := first, last
			if field == "term" {
				newer.Sample.Term++
				fresh.Sample.Term++
			} else {
				newer.Sample.Configuration++
				fresh.Sample.Configuration++
			}
			check(t, history.Fail, view, newer, first, last, attempt)
			got := check(t, history.Fail, view, newer, restart, view, first, last, attempt)
			if !slices.Contains(got.Evidence, 2) {
				t.Fatalf("omitted earlier authority observation: %+v", got)
			}
			check(t, history.Pass, view, newer, first, last, newer, fresh, attempt)
			newer.Sample.Authenticated = false
			check(t, history.Pass, view, newer, first, last, attempt)
			newer.Sample.Authenticated = true
			newer.Subject.ClusterUID = "other"
			check(t, history.Pass, view, newer, first, last, attempt)
		})
	}
	incomplete := last
	incomplete.Subject.ClusterUID = "cluster"
	incomplete.Sample.Authenticated = false
	check(t, history.Inconclusive, view, first, last, incomplete, attempt)
}
