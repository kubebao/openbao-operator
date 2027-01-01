// Package membership checks Raft evidence available to the releasing process.
package membership

import (
	"fmt"
	"slices"
	"time"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

// V1 covers three voters with the default Autopilot thresholds.
const (
	maxContact = 10 * time.Second
	maxLag     = 1000
	maxAge     = time.Minute
)

type reading struct {
	history.Event
	peers   map[string]history.Peer
	invalid string
}

type observations struct {
	view                  history.Event
	readings              []reading
	gap, retry, recovered int
	authority             raftAuthority
}

// A restart discards permission to proceed. It cannot undo a higher
// authenticated term or configuration observed for the same installation.
type raftAuthority struct {
	term, config history.Event
}

func (a *raftAuthority) observe(e history.Event) {
	if e.Sample.Term > a.term.Sample.Term {
		a.term = e
	}
	if e.Sample.Configuration > a.config.Sample.Configuration {
		a.config = e
	}
}

// CheckRelease compares the latest reading to the first healthy reading
// for these Pods and this Raft authority. Each remaining follower must
// independently demonstrate fresh contact and catch-up before submission.
func CheckRelease(before []history.Event, attempt history.Event) history.Finding {
	f := history.Finding{Rule: "VoterCaughtUpBeforeNextRelease", Attempt: attempt.ID, Verdict: history.Fail}
	s := attempt.Subject
	if s.ClusterUID == "" || s.SetUID == "" || s.Revision == "" {
		f.Reason = "missing cluster, StatefulSet or publication identity"
		return f
	}
	if attempt.Release.To < 0 || attempt.Release.To >= 3 {
		f.Reason = "release does not identify a voter ordinal"
		return f
	}
	o := project(before, attempt)
	for _, id := range []int{o.view.ID, o.gap, o.retry, o.recovered} {
		if id != 0 {
			f.Evidence = append(f.Evidence, id)
		}
	}
	for _, r := range o.readings {
		f.Evidence = append(f.Evidence, r.ID)
	}
	slices.Sort(f.Evidence)
	f.Evidence = slices.Compact(f.Evidence)
	switch {
	case len(o.readings) == 0 && o.gap != 0:
		f.Verdict, f.Reason = history.Inconclusive, "capture gap obscures the latest Raft reading"
	case len(o.readings) == 0:
		f.Reason = "missing Lifecycle Raft reading"
	default:
		return checkReadings(f, o, attempt)
	}
	return f
}

func project(before []history.Event, attempt history.Event) observations {
	var o observations
	var authority raftAuthority
	for _, e := range before {
		if e.Actor == history.Health {
			continue
		}
		if e.Kind == history.Sampled && e.Sample.Authenticated && e.Subject.ClusterUID == attempt.Subject.ClusterUID {
			authority.observe(e)
		}
		if e.Kind == history.Restarted {
			o = o.afterRestart()
			continue
		}
		if e.Subject.MayReferTo(attempt.Subject) && (e.Kind == history.Gap ||
			(e.Kind == history.Observed || e.Kind == history.Sampled) && e.Subject != attempt.Subject) {
			o.gap = e.ID
			o.readings = nil
			continue
		}
		if e.Subject.ClusterUID != attempt.Subject.ClusterUID {
			continue
		}
		if e.Subject != attempt.Subject {
			if e.Kind == history.Observed {
				o = observations{}
			}
			continue
		}
		switch e.Kind {
		case history.Committed:
			o = observations{}
		case history.Attempted, history.Rejected:
			// A rejected patch leaves the reference intact. A retry still
			// requires new workload and Raft reads, in that order.
			o.retry = e.ID
		case history.Observed:
			o.observeWorkload(e)
		case history.Sampled:
			if o.view.ID != 0 && o.view.Process != e.Process {
				o = observations{}
				continue
			}
			if o.view.ID < o.retry || o.view.ID != 0 && (o.view.View.SetGeneration <= 0 ||
				o.view.View.SetGeneration != o.view.View.ObservedGeneration) {
				o.readings = nil
				continue
			}
			o.record(e, attempt.Release.To)
		}
	}
	o.authority = authority
	return o
}

// A stored reference can survive a restart. A decision to release
// cannot. Require a new view and a new Raft reading.
func (o observations) afterRestart() observations {
	if len(o.readings) == 0 || o.view.ID == 0 || o.readings[0].invalid != "" {
		return observations{}
	}
	return observations{view: o.view, readings: o.readings[:1]}
}

func (o *observations) observeWorkload(e history.Event) {
	prev := o.view
	o.view = e
	if prev.View.SetGeneration != e.View.SetGeneration || prev.View.ObservedGeneration != e.View.ObservedGeneration ||
		prev.View.Partition != e.View.Partition || !slices.Equal(prev.View.Pods, e.View.Pods) {
		o.readings = nil
		o.recovered = 0
		return
	}
	if prev.Process == e.Process || len(o.readings) == 0 || e.View.RecoveredSample == 0 {
		return
	}
	if e.View.RecoveredSample != o.readings[0].ID {
		o.readings = nil
		return
	}
	o.recovered = e.ID
}

func (o *observations) record(e history.Event, ordinal int32) {
	var target string
	if o.view.View.HasOrderedVoters() {
		target = o.view.View.Pods[ordinal].Name
	}
	peers, reason := bind(e.Sample, o.view.View.Pods, target)
	if len(o.readings) == 2 && o.readings[0].Process != e.Process && o.recovered == 0 {
		// Two current readings no longer depend on the earlier process.
		o.readings = o.readings[1:]
	}
	if len(o.readings) > 0 {
		first := o.readings[0]
		if o.view.ID != 0 {
			o.gap = 0
		}
		// A new authority or an expired reference needs its own series.
		// An invalid sample cannot participate on either side of a comparison.
		if reason != "" || first.invalid != "" || e.At-first.At > maxAge ||
			e.Sample.Leader != first.Sample.Leader || e.Sample.Term != first.Sample.Term ||
			e.Sample.Configuration != first.Sample.Configuration {
			o.readings = nil
			o.recovered = 0
		}
	}
	o.readings = append(o.readings, reading{Event: e, peers: peers, invalid: reason})
}

func checkReadings(f history.Finding, o observations, attempt history.Event) history.Finding {
	last := o.readings[len(o.readings)-1]
	pods := o.view.View.Pods
	switch {
	case last.invalid != "":
		// A recorded contradiction is decisive even after a capture gap.
		f.Reason = last.invalid
	case last.Sample.Term < o.authority.term.Sample.Term:
		f.Evidence = append(f.Evidence, o.authority.term.ID)
		f.Reason = "Raft term predates an authenticated observation for this installation"
	case last.Sample.Configuration < o.authority.config.Sample.Configuration:
		f.Evidence = append(f.Evidence, o.authority.config.ID)
		f.Reason = "Raft configuration predates an authenticated observation for this installation"
	case last.ID < o.retry:
		f.Reason = "missing new Lifecycle Raft reading after release attempt"
	case !o.view.View.HasOrderedVoters() || o.view.View.Partition != attempt.Release.From:
		f.Reason = "Raft readings need the three Pods in ordinal order for this partition"
		if o.view.ID == 0 && o.gap != 0 {
			f.Verdict = history.Inconclusive
		}
	case attempt.At-o.readings[0].At > maxAge:
		f.Reason = "first Raft observation is older than one minute"
	case len(o.readings) < 2:
		f.Reason = "missing a second healthy Raft reading for these Pods, leader, term and configuration"
		if o.gap != 0 {
			f.Verdict = history.Inconclusive
		}
	default:
		f.Reason = checkProgress(pods, o.readings, pods[attempt.Release.To].Name)
		if f.Reason == "" && o.readings[0].Process != attempt.Process && o.recovered == 0 {
			f.Verdict, f.Reason = history.Inconclusive, "missing read-back of the earlier Raft reference"
		} else if f.Reason == "" {
			f.Verdict = history.Pass
		}
	}
	slices.Sort(f.Evidence)
	f.Evidence = slices.Compact(f.Evidence)
	return f
}

func bind(sample history.Sample, pods []history.Pod, target string) (map[string]history.Peer, string) {
	if !sample.Authenticated || sample.Term == 0 || sample.Configuration == 0 {
		return nil, "missing authenticated Raft term or configuration"
	}
	if len(sample.Voters) != 3 {
		return nil, "expected exactly three voters"
	}
	peers := make(map[string]history.Peer, len(pods))
	for _, peer := range sample.Voters {
		if !peer.Healthy || peer.Index == 0 || peer.Contact < 0 {
			return nil, fmt.Sprintf("missing healthy Raft evidence for %s", peer.Name)
		}
		if _, exists := peers[peer.Name]; exists || peer.Name == "" || peer.PodUID == "" {
			return nil, "missing or duplicate Raft member identity"
		}
		peers[peer.Name] = peer
	}
	seen := map[string]bool{}
	for _, pod := range pods {
		if pod.Name == "" || pod.UID == "" || seen[pod.UID] || peers[pod.Name].PodUID != pod.UID {
			return nil, fmt.Sprintf("voting membership does not identify current Pod %s", pod.Name)
		}
		seen[pod.UID] = true
	}
	if _, ok := peers[sample.Leader]; !ok {
		return nil, "leader is not a current voter"
	}
	return peers, checkBounds(sample, peers[sample.Leader].Index, target)
}

func checkBounds(sample history.Sample, leader uint64, target string) string {
	for _, peer := range sample.Voters {
		if peer.Name == target {
			continue
		}
		if peer.Contact > maxContact {
			return fmt.Sprintf("voter %s contact age %s exceeds %s", peer.Name, peer.Contact, maxContact)
		}
		if peer.Index < leader && leader-peer.Index > maxLag {
			return fmt.Sprintf("voter %s trails the leader by %d logs", peer.Name, leader-peer.Index)
		}
	}
	return ""
}

func checkProgress(pods []history.Pod, readings []reading, target string) string {
	first, last := readings[0], readings[len(readings)-1]
	leader := first.Sample.Leader
	required := first.peers[leader].Index
	if last.peers[leader].Index < required {
		return "leader index regressed"
	}
	for _, pod := range pods {
		if pod.Name == leader || pod.Name == target {
			continue
		}
		old, now := first.peers[pod.Name], last.peers[pod.Name]
		if now.Index < required || now.Index < old.Index {
			return fmt.Sprintf("voter %s fell behind its prior index or leader index %d", pod.Name, required)
		}
		// A decrease from any prior age at the reference index proves
		// a heartbeat. A growing age alone never proves fresh contact.
		bound := old.Contact
		for _, r := range readings[1 : len(readings)-1] {
			if peer := r.peers[pod.Name]; peer.Index == old.Index {
				bound = max(bound, peer.Contact)
			}
		}
		if now.Index == old.Index && now.Contact >= bound {
			return fmt.Sprintf("voter %s has no fresh heartbeat or replication progress", pod.Name)
		}
	}
	return ""
}
