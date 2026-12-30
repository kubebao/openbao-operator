package coordination

import "slices"

type edge struct {
	action action
	to     state
}

type graph struct {
	states []state
	path   map[state][]action
	out    map[state][]edge
}

// Keep every edge, including those to previously visited states. Breadth-first
// discovery in action order gives each state a reproducible shortest prefix.
func explore(p policy) graph {
	g := graph{
		states: []state{{}},
		path:   map[state][]action{{}: nil},
		out:    make(map[state][]edge),
	}
	for i := 0; i < len(g.states); i++ {
		s := g.states[i]
		for a := range actionCount {
			next, enabled := s.step(p, a)
			if !enabled {
				continue
			}
			g.out[s] = append(g.out[s], edge{a, next})
			if _, seen := g.path[next]; !seen {
				g.states = append(g.states, next)
				g.path[next] = append(slices.Clone(g.path[s]), a)
			}
		}
	}
	return g
}

// A safe grant requires evidence before the transfer. Also check the actual
// effect, even on paths that have already violated the handoff rule.
func violation(s state, a action) string {
	switch {
	case s.permission == paused && (a == runBackup || a == restartForResize || a == reserveUpgrade ||
		a == dispatchExecutor || a == grantRestore):
		return "NewWorkWhilePaused"
	case (a == runBackup || a == restartForResize || a == reserveUpgrade) && s.owner != free:
		return "ConflictingReservation"
	case a == reserveUpgrade && !s.storageReady:
		return "PrematureReservation"
	case a == dispatchExecutor && (!s.accepted || !s.storageReady || s.owner != upgrade):
		return "UnauthorizedDispatch"
	case a == grantRestore && (!s.restoreRequested || s.owner != upgrade):
		return "InvalidHandoff"
	case a == grantRestore && (s.sender != retired || s.effect != confirmed):
		return "NoOutstandingEffectHandoff"
	case a == applyEffect && (s.owner == restore || s.restoreDone):
		return "DelayedEffectAfterHandoff"
	}
	return ""
}

// A closed walk is weakly fair if each required action is taken or disabled
// somewhere on the walk. Revisit a state when the outstanding set changes.
// This also finds fair walks composed of several individually unfair loops.
func (g graph) fairLoop(start state, eventualResolution bool) []action {
	type obligations [actionCount]bool
	type visit struct {
		state state
		owed  obligations
	}
	seen := make(map[visit]bool)
	var loop []action
	var search func(state, obligations) bool
	search = func(s state, owed obligations) bool {
		if s.complete() {
			return false
		}
		var continuous obligations
		for _, e := range g.out[s] {
			continuous[e.action] = owed[e.action]
		}
		key := visit{s, continuous}
		if seen[key] {
			return false
		}
		seen[key] = true
		for _, e := range g.out[s] {
			left := continuous
			left[e.action] = false
			loop = append(loop, e.action)
			if (e.to == start && left == obligations{}) || search(e.to, left) {
				return true
			}
			loop = loop[:len(loop)-1]
		}
		return false
	}
	var required obligations
	for a := range actionCount {
		required[a] = a != wait && a != pause
	}
	required[applyEffect], required[confirmEffect] = eventualResolution, eventualResolution
	search(start, required)
	return loop
}
