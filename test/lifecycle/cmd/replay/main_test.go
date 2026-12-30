package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/backup"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/recovery"
	"github.com/kubebao/openbao-operator/test/lifecycle/upgrade"
)

func TestReplaySnapshot(t *testing.T) {
	a := upgrade.Attempt{ClusterUID: "c", Target: "B", From: "A", Transition: "upgrade", AttemptID: "one"}
	execution := backup.Execution{ClusterUID: "c", ID: "request", JobUID: "job"}
	job := backup.Job{
		Execution: execution, From: "A", Target: "B", Transition: "upgrade", AttemptID: "one", PreUpgrade: true,
	}
	receipt := backup.Receipt{Execution: execution, CaptureID: "snapshot", Succeeded: true}
	data := recovery.Data{ClusterUID: "c", Epoch: 1}
	trace := lifecycle.SnapshotTrace{Version: lifecycle.SnapshotVersion, Events: []lifecycle.SnapshotEvent{
		{Process: 1, Kind: lifecycle.SnapshotAccepted, Attempt: a},
		{Process: 1, Kind: lifecycle.SnapshotJob, Job: job},
		{Process: 1, Kind: lifecycle.SnapshotCaptured, Data: data, CaptureID: "snapshot"},
		{Process: 1, Kind: lifecycle.SnapshotResult, Receipt: receipt},
		{Process: 1, Kind: lifecycle.SnapshotData, Data: data},
		{Process: 1, Kind: lifecycle.SnapshotDisruption, Attempt: a, CaptureID: "snapshot"},
	}}
	file := filepath.Join(t.TempDir(), "observations.json")
	check := func(want history.Verdict) {
		t.Helper()
		raw, err := json.Marshal(trace)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, raw, 0600))
		var out bytes.Buffer
		err = run([]string{"snapshot", file}, &out)
		if want == history.Pass {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, string(want))
		}
		var got []history.Finding
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		require.Len(t, got, 1)
		require.Equal(t, want, got[0].Verdict)
		require.Equal(t, len(trace.Events), got[0].Attempt)
	}
	check(history.Pass)
	trace.Events[2].Data.Epoch = 2
	check(history.Fail)
	trace.Events[2].Kind = lifecycle.SnapshotGap
	check(history.Inconclusive)

	// Legacy recordings omit publication identity. When present it must
	// survive replay, as must a restore the manager did not observe.
	a.PoolUID, a.TargetHash = "voters", "target"
	trace.Events[0].Attempt, trace.Events[5].Attempt = a, a
	trace.Events[1].Job.PoolUID, trace.Events[1].Job.TargetHash = a.PoolUID, a.TargetHash
	trace.Events[2].Kind, trace.Events[2].Data = lifecycle.SnapshotCaptured, data
	restored := lifecycle.SnapshotEvent{
		Process: 1, Kind: lifecycle.SnapshotRestored, Data: recovery.Data{ClusterUID: "c", Epoch: 2},
	}
	trace.Events = slices.Insert(trace.Events, 1, restored)
	check(history.Fail)
	trace.Events[3].Data, trace.Events[5].Data = restored.Data, restored.Data
	check(history.Pass)
	trace.Events[2].Job.PoolUID = "replacement"
	check(history.Fail)
	require.Error(t, run([]string{"voter", file}, &bytes.Buffer{}))
}

func TestReplayVoter(t *testing.T) {
	file := filepath.Join(t.TempDir(), "history.json")
	var trace history.Trace
	trace.Record(history.Event{Kind: history.Observed, Actor: history.Lifecycle, Process: 1})
	for _, action := range []bool{false, true} {
		if action {
			trace.Record(history.Event{Kind: history.Attempted, Actor: history.Lifecycle, Process: 1,
				Release: history.Release{From: 3, To: 2}})
		}
		raw, err := json.Marshal(trace)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, raw, 0600))
		var out bytes.Buffer
		err = run([]string{"voter", file}, &out)
		if !action {
			require.ErrorContains(t, err, string(history.Inconclusive))
			continue
		}
		require.ErrorContains(t, err, string(history.Fail))
		var got []history.Finding
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		require.Len(t, got, 2)
		require.Equal(t, 2, got[0].Attempt)
	}
}

func TestMalformedReplay(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bad.json")
	for _, raw := range []string{
		"", "{}", `{"Version":2,"Events":[{}]}`, `{"Version":1,"Version":1,"Events":[{}]}`,
		`{"Version":1,"Events":[{"extra":true}]}`,
	} {
		require.NoError(t, os.WriteFile(file, []byte(raw), 0600))
		for _, kind := range []string{"snapshot", "voter"} {
			var out bytes.Buffer
			require.Error(t, run([]string{kind, file}, &out))
			require.Empty(t, out.String())
		}
	}
}
