package history

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRecordPreservesDeliveredEvidence(t *testing.T) {
	var trace Trace
	pods := []Pod{{UID: "before"}}
	peers := []Peer{{Index: 12}}
	trace.Record(Event{Process: 1, Actor: Lifecycle, Kind: Observed, View: View{Pods: pods}})
	trace.Record(Event{Process: 1, Actor: Lifecycle, Kind: Sampled, Sample: Sample{Voters: peers}})
	pods[0].UID = "after"
	peers[0].Index++
	data, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Events[0].View.Pods[0].UID != "before" || got.Events[1].Sample.Voters[0].Index != 12 {
		t.Fatalf("readings changed during replay: %s", data)
	}
}

func TestRejectInvalidTrace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Trace)
	}{
		{"version", func(h *Trace) { h.Version++ }},
		{"forward reference", func(h *Trace) {
			h.Record(Event{Process: 2, Actor: Lifecycle, Kind: Observed, View: View{RecoveredSample: 5}})
		}},
		{"reference to a write", func(h *Trace) {
			h.Record(Event{Process: 2, Actor: Lifecycle, Kind: Observed, View: View{RecoveredSample: 2}})
		}},
		{"reference to same process", func(h *Trace) {
			h.Record(Event{Process: 2, Actor: Lifecycle, Kind: Sampled})
			h.Record(Event{Process: 2, Actor: Lifecycle, Kind: Observed, View: View{RecoveredSample: 5}})
		}},
		{"future cause", func(h *Trace) { h.Events[1].Cause = 3 }},
		{"wrong action", func(h *Trace) { h.Events[1].Release.To++ }},
		{"unknown kind", func(h *Trace) { h.Events[1].Kind = "unknown" }},
		{"lost without commit", func(h *Trace) { h.Events[2].Cause = 1 }},
		{"missing restart", func(h *Trace) { h.Events[3].Kind = Observed }},
		{"time reversal", func(h *Trace) { h.Events[1].At = 5 }},
		{"reordered", func(h *Trace) { h.Events[1].ID = 1 }},
		{"duplicate commit", func(h *Trace) { h.Record(h.Events[1]); h.Events[4].Process = 2 }},
		{"contradictory outcome", func(h *Trace) {
			h.Record(Event{Process: 2, Actor: API, Kind: Rejected, Cause: 1, Release: h.Events[0].Release})
		}},
		{"duplicate lost reply", func(h *Trace) { h.Record(h.Events[2]); h.Events[4].Process = 2 }},
		{"incorrect restart cause", func(h *Trace) { h.Events[3].Cause = 3 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h Trace
			action := Release{From: 3, To: 2}
			h.Record(Event{Process: 1, Actor: Lifecycle, Kind: Attempted, Release: action})
			h.Record(Event{Process: 1, Actor: API, Kind: Committed, Cause: 1, Release: action})
			h.Record(Event{Process: 1, Actor: API, Kind: Lost, Cause: 2, Release: action})
			h.Record(Event{Process: 2, Actor: Lifecycle, Kind: Restarted})
			if err := h.Validate(); err != nil {
				t.Fatal(err)
			}
			tc.change(&h)
			if err := h.Validate(); err == nil {
				t.Fatal("invalid recording accepted")
			}
		})
	}
}

func TestRecordedZeroNeedsAnObservation(t *testing.T) {
	var trace Trace
	trace.Record(Event{Process: 1, Actor: Lifecycle, Kind: Sampled, Sample: Sample{Voters: []Peer{{Contact: 0}}}})
	trace.Record(Event{Process: 1, Actor: Lifecycle, Kind: Attempted, Release: Release{From: 1, To: 0}})
	data, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(data); err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ from, to string }{
		{`,"At":0`, ""}, {`,"Contact":0`, ""}, {`"Contact":0`, `"Contact":null`}, {`,"To":0`, ""},
	} {
		missing := bytes.Replace(data, []byte(change.from), []byte(change.to), 1)
		if bytes.Equal(data, missing) {
			t.Fatalf("fixture lacks %s", change.from)
		}
		if _, err := Decode(missing); err == nil {
			t.Errorf("accepted missing %s", change.from)
		}
	}
}
