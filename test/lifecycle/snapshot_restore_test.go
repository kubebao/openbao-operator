package lifecycle_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

// R1 changes only the protected data. The restore request is gone when the
// manager restarts. The recorder witnessed the replacement, but the manager
// must establish continuity independently of that observation.
func TestSnapshotRestoreEffect(t *testing.T) {
	a := rollingAttempt()
	oldJob, late, old := snapshotFacts(a, "old", 1)
	job, receipt, fresh := snapshotFacts(a, "fresh", 2)
	accepted := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a}
	restore := snapshotEvent{Process: 1, Kind: lifecycle.SnapshotRestored, Data: fresh.Data}
	read := snapshotEvent{Kind: lifecycle.SnapshotData, Data: fresh.Data}
	action := snapshotEvent{
		Kind: lifecycle.SnapshotDisruption, Attempt: a, SelectionRequired: true, CaptureID: "fresh",
	}
	events := []snapshotEvent{
		accepted, oldJob, old, restore,
		accepted, oldJob, old, read, job, fresh, receipt, late, action,
	}
	for i := 4; i < len(events); i++ {
		events[i].Process = 2
	}
	f := checkSnapshot(t, events, history.Pass, 13, "")
	require.Equal(t, []int{1, 4, 5, 8, 9, 10, 11}, f.Evidence)

	// Even a verified replacement in the same process does not substitute
	// for a missing read. Losing the read in the recording is inconclusive.
	missing := slices.Delete(slices.Clone(events), 7, 8)
	missing[3].Process = 2
	checkSnapshot(t, missing, history.Fail, 12, "missing current data observation")
	missing = slices.Clone(events)
	missing[7].Kind = lifecycle.SnapshotGap
	checkSnapshot(t, missing, history.Inconclusive, 13, "gap")

	// Select the old result even though the new one arrived first.
	stale := slices.Clone(events)
	stale[12].CaptureID = "old"
	checkSnapshot(t, stale, history.Fail, 13, "does not cover")
	// The missing read cannot change which capture the action selected
	// or erase the independently witnessed replacement.
	stale[7].Kind = lifecycle.SnapshotGap
	f = checkSnapshot(t, stale, history.Fail, 13, "does not cover")
	require.Contains(t, f.Evidence, 3)
	require.Contains(t, f.Evidence, 4)

	// Without the observed restore, every delivery to the new manager
	// agrees on the old data. Later recapture cannot repair this attempt.
	staleRead := events[7]
	staleRead.Data = old.Data
	early := slices.Insert(slices.Clone(events), 7, staleRead, events[11], stale[12])
	f = checkSnapshot(t, early, history.Fail, 10, "predates a known restore")
	require.Equal(t, "RecoveryEvidenceCurrent", f.Rule)
	require.Contains(t, f.Evidence, 4)
	early[3].Data.ClusterUID = "unrelated-installation"
	checkSnapshot(t, early, history.Pass, 10, "")
	early[3] = snapshotEvent{Process: 1, Kind: lifecycle.SnapshotGap}
	checkSnapshot(t, early, history.Inconclusive, 10, "gap")

	// A second data replacement invalidates the recapture too.
	again := restore
	again.Process, again.Data.Epoch = 2, 3
	checkSnapshot(t, slices.Insert(slices.Clone(events), 12, again), history.Fail, 14, "predates")
	// A repeated epoch or an unresolved effect cannot prove replacement.
	restore.Process = 2
	again.Data.Pending = true
	for _, invalid := range []snapshotEvent{restore, again} {
		checkSnapshot(t, slices.Insert(slices.Clone(events), 12, invalid), history.Inconclusive, 14, "gap")
	}
}
