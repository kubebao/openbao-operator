---
name: model-check-design
description: Check a design with a small throwaway model before you write code that hands over control.
---

# Skill: model-check-design

Use this skill before you write the code, when at least one of these is true:

- Two operations or controllers hand over control, such as an upgrade that gives way to a restore.
- One operation waits for another, and that one could be waiting for the first.
- A request can still take effect after its sender has stopped.

Skip it when one controller does the steps in a fixed order. An ordinary test of that order is enough.

A model proves something about the design, never about the operator. Do not commit it. Commit the tests from step 5.

## Checklist

1. Write the question in one sentence. Example: "Can an accepted upgrade block the restart that it waits for?"
2. Copy the example below to a scratch directory outside the repository. Change `state`, `step`, `broken` and `done`.
   - Keep `state` small and comparable. Record facts, not times or counters.
   - Make one action per write or external event. Never combine two writes in one action: the gap between them is
     where designs fail.
   - Add an action for each event that you cannot prevent: a pause, a late effect, another request.
3. Run it. It visits every reachable state, prints the shortest path to a broken rule, and prints the states that
   can no longer finish.
4. Break the design on purpose and run it again. A model that does not report the mistake proves nothing.
5. Write an ordinary test of the real code for each rule that the design needs. Remove the check in the code and
   confirm that the test fails.
6. Put the question, the rules and the assumptions in the pull request description.

The example does not find starvation: a loop, such as taking and releasing the lock again and again, that another
action never gets through. Look for such loops by hand.

## Example

A voter restart finishes a storage expansion, and it cannot run while an operation holds the lock.

```go
package model

import (
	"slices"
	"testing"
)

type state struct{ storageReady, upgradeHolds, upgraded bool }

func (s state) done() bool { return s.storageReady && s.upgraded && !s.upgradeHolds }

var actions = []string{"RestartVoter", "ReserveUpgrade", "FinishUpgrade"}

// step returns the next state, and whether the action is possible in this one.
func (s state) step(action string) (state, bool) {
	possible := false
	switch action {
	case "RestartVoter":
		possible = !s.storageReady && !s.upgradeHolds
		s.storageReady = true
	case "ReserveUpgrade":
		possible = s.storageReady && !s.upgradeHolds && !s.upgraded // Remove storageReady to see a deadlock.
		s.upgradeHolds = true
	case "FinishUpgrade":
		possible = s.upgradeHolds && s.storageReady
		s.upgradeHolds, s.upgraded = false, true
	}
	return s, possible
}

// broken names the safety rule that this action breaks.
func broken(s state, action string) string {
	if action == "RestartVoter" && s.upgradeHolds {
		return "voter restarted during an upgrade"
	}
	return ""
}

func TestDesign(t *testing.T) {
	start := state{}
	path, before := map[state][]string{start: nil}, map[state][]state{}
	states := []state{start}
	for i := 0; i < len(states); i++ {
		s := states[i]
		for _, a := range actions {
			next, possible := s.step(a)
			if !possible {
				continue
			}
			if rule := broken(s, a); rule != "" {
				t.Errorf("%s: %v then %s", rule, path[s], a)
			}
			before[next] = append(before[next], s)
			if _, seen := path[next]; !seen {
				path[next] = append(slices.Clone(path[s]), a)
				states = append(states, next)
			}
		}
	}

	// Walk back from the finished states. Every other state is stuck.
	finishes := map[state]bool{}
	var walk func(state)
	walk = func(s state) {
		if !finishes[s] {
			finishes[s] = true
			for _, b := range before[s] {
				walk(b)
			}
		}
	}
	for _, s := range states {
		if s.done() {
			walk(s)
		}
	}
	for _, s := range states {
		if !finishes[s] {
			t.Errorf("cannot finish after %v: %+v", path[s], s)
		}
	}
}
```

## Rules that an earlier model found

- An upgrade reserves the cluster only when storage is ready. Otherwise, it blocks the restart that finishes the
  expansion (`TestUpgradeWaitsForStorageExpansion`).
- An operation does not take and release the lock repeatedly while it waits. Other operations could starve.
- A restore takes over only when the previous worker has stopped and its last effect is known. A stopped worker does
  not cancel a request that it already sent.
