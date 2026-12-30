// Package history records the ordered observations and effects of a simulated
// voter rollout. It contains no controller decisions or membership policy.
package history

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"
)

const Version = 1

type Kind string

const (
	Observed  Kind = "workload-observed"
	Sampled   Kind = "raft-sampled"
	Attempted Kind = "release-attempted"
	Committed Kind = "release-committed"
	Rejected  Kind = "release-rejected"
	Lost      Kind = "reply-lost"
	Restarted Kind = "manager-restarted"
	Gap       Kind = "capture-gap"
)

type Actor string

const (
	Lifecycle Actor = "lifecycle"
	Health    Actor = "health"
	API       Actor = "api"
)

type Subject struct {
	ClusterUID string
	SetUID     string
	Revision   string
}

// MayReferTo scopes incomplete observations. A missing identifier cannot
// establish that a capture gap belongs to a different publication.
func (s Subject) MayReferTo(target Subject) bool {
	return (s.ClusterUID == "" || s.ClusterUID == target.ClusterUID) &&
		(s.SetUID == "" || s.SetUID == target.SetUID) &&
		(s.Revision == "" || s.Revision == target.Revision)
}

// Pod identifies an observed ordinal. The position in View.Pods is its ordinal.
type Pod struct {
	Name     string
	UID      string
	Revision string
	Ready    bool
}

type View struct {
	ClusterGeneration  int64  `json:",omitempty"`
	SetGeneration      int64  `json:",omitempty"`
	ObservedGeneration int64  `json:",omitempty"`
	ResourceVersion    string `json:",omitempty"`
	// RecoveredSample identifies the earlier Raft reading whose stored
	// reference Lifecycle read back after a restart. Zero means unknown.
	RecoveredSample int `json:",omitempty"`
	Partition       int32
	Pods            []Pod
}

// HasOrderedVoters checks the V1 workload positions before either release
// rule uses a partition as an index. Raft samples have no ordering requirement.
func (v View) HasOrderedVoters() bool {
	if len(v.Pods) != 3 {
		return false
	}
	base, ok := strings.CutSuffix(v.Pods[0].Name, "-0")
	return ok && base != "" && v.Pods[1].Name == base+"-1" && v.Pods[2].Name == base+"-2"
}

// Peer binds a membership reading to the Pod for which it was obtained.
// Contact is the age of the last contact, not a local timestamp.
type Peer struct {
	Name    string
	PodUID  string
	Healthy bool
	Index   uint64
	Contact time.Duration
}

type Sample struct {
	Authenticated bool
	Leader        string
	Term          uint64
	Configuration uint64
	Voters        []Peer
}

type Release struct {
	From int32
	To   int32
}

// Event.ID starts at one. Cause links the outcome to the attempt, and a
// lost reply to its commit. At is logical time since the start of the run.
// Observations belong only to the named actor and manager incarnation.
type Event struct {
	ID      int
	Cause   int `json:",omitempty"`
	At      time.Duration
	Process int
	Actor   Actor
	Kind    Kind
	Subject Subject
	View    View    `json:",omitzero"`
	Sample  Sample  `json:",omitzero"`
	Release Release `json:",omitzero"`
}

type Trace struct {
	Version int
	Events  []Event
}

// Record copies the readings. Later changes to an actor's buffers cannot
// change the evidence for an earlier decision.
func (t *Trace) Record(event Event) int {
	if len(t.Events) == 0 {
		t.Version = Version
	}
	event.ID = len(t.Events) + 1
	event.View.Pods = slices.Clone(event.View.Pods)
	event.Sample.Voters = slices.Clone(event.Sample.Voters)
	t.Events = append(t.Events, event)
	return event.ID
}

// Decode rejects recordings whose format or causal order cannot be replayed.
func Decode(data []byte) (Trace, error) {
	var trace Trace
	err := jsonv2.Unmarshal(data, &trace, jsonv2.RejectUnknownMembers(true), json.FormatDurationAsNano(true))
	if err != nil {
		return Trace{}, fmt.Errorf("read rollout history: %w", err)
	}
	if err := trace.Validate(); err != nil {
		return Trace{}, err
	}
	if err := checkRecordedZeros(data, trace); err != nil {
		return Trace{}, err
	}
	return trace, nil
}

// Zero is a valid timestamp, a fresh heartbeat and the last partition.
// Check field presence at the wire boundary before using those values.
func checkRecordedZeros(data []byte, trace Trace) error {
	var wire struct {
		Events []struct {
			At      *int64
			Sample  struct{ Voters []struct{ Contact *int64 } }
			Release struct{ To *int32 }
		}
	}
	if err := jsonv2.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("read rollout fields: %w", err)
	}
	for i, event := range wire.Events {
		if event.At == nil {
			return fmt.Errorf("event %d: missing logical time", i+1)
		}
		switch trace.Events[i].Kind {
		case Sampled:
			for j, peer := range event.Sample.Voters {
				if peer.Contact == nil {
					return fmt.Errorf("event %d: missing contact age for peer %d", i+1, j)
				}
			}
		case Attempted, Committed, Rejected, Lost:
			if event.Release.To == nil {
				return fmt.Errorf("event %d: missing partition target", i+1)
			}
		}
	}
	return nil
}

func (t Trace) Validate() error {
	if t.Version != Version || len(t.Events) == 0 {
		return fmt.Errorf("unsupported or empty rollout history (version %d)", t.Version)
	}
	var last time.Duration
	process := 1
	outcomes := make(map[int]int)
	for i, e := range t.Events {
		if e.Kind == Restarted {
			process++
		}
		if e.ID != i+1 || e.At < last || e.Process != process || e.Cause < 0 || e.Cause >= e.ID {
			return fmt.Errorf("invalid order or process at event %d", i+1)
		}
		if err := t.checkEvent(e); err != nil {
			return fmt.Errorf("event %d: %w", e.ID, err)
		}
		if e.Cause != 0 {
			if first, ok := outcomes[e.Cause]; ok {
				return fmt.Errorf("events %d and %d both resolve event %d", first, e.ID, e.Cause)
			}
			outcomes[e.Cause] = e.ID
		}
		last = e.At
	}
	return nil
}

func (t Trace) checkEvent(e Event) error {
	if id := e.View.RecoveredSample; id != 0 {
		if id < 1 || id >= e.ID || e.Kind != Observed || e.Actor != Lifecycle {
			return fmt.Errorf("invalid recovered sample %d", id)
		}
		source := t.Events[id-1]
		if source.Kind != Sampled || source.Actor != Lifecycle || source.Process >= e.Process {
			return fmt.Errorf("sample %d is not an earlier Lifecycle process reading", id)
		}
	}
	if e.Cause != 0 && e.Kind != Committed && e.Kind != Rejected && e.Kind != Lost {
		return fmt.Errorf("unexpected API cause for %s", e.Kind)
	}
	switch e.Kind {
	case Observed, Sampled, Gap:
		if e.Actor != Lifecycle && e.Actor != Health {
			return fmt.Errorf("unknown observer %q", e.Actor)
		}
	case Restarted, Attempted:
		if e.Actor != Lifecycle {
			return fmt.Errorf("unexpected actor %q for %s", e.Actor, e.Kind)
		}
	case Committed, Rejected, Lost:
		if e.Cause == 0 || e.Actor != API {
			return fmt.Errorf("missing API cause for %s", e.Kind)
		}
		cause := t.Events[e.Cause-1]
		want := Attempted
		if e.Kind == Lost {
			want = Committed
		}
		if cause.Kind != want || cause.Subject != e.Subject || cause.Release != e.Release {
			return fmt.Errorf("%s does not match %s %d", e.Kind, want, e.Cause)
		}
	default:
		return fmt.Errorf("unknown event kind %q", e.Kind)
	}
	return nil
}

type Verdict string

const (
	Pass          Verdict = "pass"
	Fail          Verdict = "fail"
	Inconclusive  Verdict = "inconclusive"
	NotApplicable Verdict = "not-applicable"
)

// Finding cites the attempted release and the observations used to judge it.
type Finding struct {
	Rule     string
	Attempt  int
	Verdict  Verdict
	Evidence []int
	Reason   string
}
