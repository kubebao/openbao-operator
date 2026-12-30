package coordination

import (
	"maps"
	"slices"
	"testing"
)

func TestC2(t *testing.T) {
	for _, tc := range []struct {
		name               string
		policy             policy
		eventualResolution bool
		want               []string
	}{
		{"protected", protected, true, nil},
		{"no eventual resolution", protected, false, []string{"InFlightHold", "UnconfirmedHold"}},
		{"hold before resize", holdWhileBlocked, true, []string{"PrematureReservation", "ResizeBlocked"}},
		{"repeat acquisition", reacquireWhileBlocked, true, []string{"PrematureReservation", "ResizeStarved"}},
		{"unsafe handoff", unsafeHandoff, true, []string{"DelayedEffectAfterHandoff", "NoOutstandingEffectHandoff"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := explore(tc.policy)
			checkReachability(t, g, tc.policy)
			witnesses := make(map[string]bool)
			transitions := 0
			for _, s := range g.states {
				for _, e := range g.out[s] {
					transitions++
					if rule := violation(s, e.action); rule != "" && !witnesses[rule] {
						t.Logf("%s: %v", rule, append(slices.Clone(g.path[s]), e.action))
						witnesses[rule] = true
					}
				}
				if loop := g.fairLoop(s, tc.eventualResolution); len(loop) != 0 {
					result := classifyLoop(s, loop)
					if !witnesses[result] {
						t.Logf("%s: %v repeat %v", result, g.path[s], loop)
						witnesses[result] = true
					}
				}
			}
			t.Logf("%d reachable states, %d transitions including Wait", len(g.states), transitions)
			if got := slices.Sorted(maps.Keys(witnesses)); !slices.Equal(got, tc.want) {
				t.Fatalf("findings = %v, want %v", got, tc.want)
			}
		})
	}
}

func classifyLoop(s state, loop []action) string {
	if s.owner == upgrade && s.restoreRequested && !s.restoreDone && s.permission != paused &&
		s.sender == retired && slices.Equal(loop, []action{wait}) {
		switch s.effect {
		case inFlight:
			return "InFlightHold"
		case applied:
			return "UnconfirmedHold"
		}
	}
	switch {
	case s.owner == upgrade && !s.storageReady && slices.Equal(loop, []action{wait}):
		return "ResizeBlocked"
	case !s.storageReady && (slices.Equal(loop, []action{reserveUpgrade, releaseForResize}) ||
		slices.Equal(loop, []action{releaseForResize, reserveUpgrade})):
		return "ResizeStarved"
	default:
		return "UnexpectedFairLoop"
	}
}

// Work backwards from success. Even a path to success from every reachable
// state does not rule out starvation in the repeated acquisition policy.
func checkReachability(t *testing.T, g graph, p policy) {
	t.Helper()
	parents := make(map[state][]state)
	reached := make(map[state]bool)
	var queue []state
	for _, s := range g.states {
		for _, e := range g.out[s] {
			parents[e.to] = append(parents[e.to], s)
		}
		if s.complete() {
			queue = append(queue, s)
			reached[s] = true
		}
	}
	if len(queue) == 0 {
		t.Fatal("success is unreachable")
	}
	t.Logf("success: %v", g.path[queue[0]])
	for i := 0; i < len(queue); i++ {
		for _, s := range parents[queue[i]] {
			if !reached[s] {
				reached[s] = true
				queue = append(queue, s)
			}
		}
	}
	for _, s := range g.states {
		blocked := p == holdWhileBlocked && s.owner == upgrade && !s.storageReady
		if reached[s] == blocked {
			t.Fatalf("after %v: can reach success = %t, want %t", g.path[s], reached[s], !blocked)
		}
	}
}

func TestWeakFairness(t *testing.T) {
	// Each action remains enabled at every visit. Neither one-action loop
	// suffices. A search that stops at the first return misses the fair walk.
	start := state{accepted: true}
	g := graph{out: map[state][]edge{
		start: {{runBackup, start}, {restartForResize, start}, {wait, start}},
	}}
	if loop := g.fairLoop(start, true); !slices.Equal(loop, []action{runBackup, restartForResize}) {
		t.Fatalf("expected a fair walk with both actions, got %v", loop)
	}
	// Now the restart takes the only exit. Returning without it is unfair.
	g.out[start][1].to = state{accepted: true, storageReady: true}
	if loop := g.fairLoop(start, true); len(loop) != 0 {
		t.Fatalf("ignored a continuously enabled restart: %v", loop)
	}
}

func TestHandoffEvidence(t *testing.T) {
	for _, tc := range []struct {
		sender sender
		effect effect
		safe   bool
	}{
		{dispatched, none, false},
		{retired, inFlight, false},
		{retired, applied, false},
		{sent, confirmed, false},
		{retired, confirmed, true},
	} {
		s := state{accepted: true, storageReady: true, owner: upgrade, restoreRequested: true,
			sender: tc.sender, effect: tc.effect}
		_, enabled := s.step(protected, grantRestore)
		rule := violation(s, grantRestore)
		wantRule := "NoOutstandingEffectHandoff"
		if tc.safe {
			wantRule = ""
		}
		if enabled != tc.safe || rule != wantRule {
			t.Fatalf("%+v: grant enabled = %t, violation = %q, want safe = %t", s, enabled, rule, tc.safe)
		}
	}
}

func TestPauseAfterDispatch(t *testing.T) {
	// A pause cannot recall the executor. Even after it retires and the
	// effect is confirmed, restore needs fresh permission to take ownership.
	var s state
	for _, a := range []action{
		acceptUpgrade, runBackup, restartForResize, reserveUpgrade, dispatchExecutor,
		requestRestore, pause, sendRequest, retireExecutor, applyEffect, confirmEffect,
		resume, grantRestore, finishRestore,
	} {
		if a == resume {
			_, enabled := s.step(protected, grantRestore)
			if rule := violation(s, grantRestore); enabled || rule != "NewWorkWhilePaused" {
				t.Fatalf("while paused: grant enabled = %t, violation = %q", enabled, rule)
			}
		}
		next, enabled := s.step(protected, a)
		if !enabled || violation(s, a) != "" {
			t.Fatalf("%s blocked or unsafe in %+v", a, s)
		}
		s = next
	}
	if !s.complete() {
		t.Fatalf("restore did not complete: %+v", s)
	}
}
