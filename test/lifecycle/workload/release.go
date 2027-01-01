// Package workload checks voter replacement against the locked V1 publication.
package workload

import (
	"fmt"
	"slices"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

const voters = 3

// CheckRelease checks a proposed partition change against the validated prefix
// before submission. The original Pods and committed effects survive a restart
// as comparison points. Only a read by the current process can establish readiness.
func CheckRelease(before []history.Event, attempt history.Event) history.Finding {
	f := history.Finding{Rule: "VoterReleaseMatchesPublication", Attempt: attempt.ID, Verdict: history.Fail}
	s, step := attempt.Subject, attempt.Release
	if s.ClusterUID == "" || s.SetUID == "" || s.Revision == "" {
		f.Reason = "missing cluster, StatefulSet or publication identity"
		return f
	}
	if step.From < 1 || step.From > voters || step.To != step.From-1 {
		f.Reason = "release must lower the partition by one from 3, 2 or 1"
		return f
	}

	p, reason := project(before, attempt)
	f.Evidence = p.evidence
	switch {
	case reason != "":
		f.Reason = reason
	case p.partition != step.From:
		f.Reason = fmt.Sprintf("committed partition is %d, attempted release from %d", p.partition, step.From)
	case p.gap != 0:
		f.Evidence = append(f.Evidence, p.gap)
		f.Verdict, f.Reason = history.Inconclusive, "capture gap obscures the latest workload read"
	case p.current.ID == 0:
		f.Reason = "missing current Lifecycle workload read"
	case p.current.View.SetGeneration < p.latest.View.SetGeneration:
		f.Evidence = append(f.Evidence, p.latest.ID, p.current.ID)
		slices.Sort(f.Evidence)
		f.Evidence = slices.Compact(f.Evidence)
		f.Reason = "StatefulSet generation predates an observed publication of this UID"
	default:
		if p.current.ID != p.locked.ID {
			f.Evidence = append(f.Evidence, p.current.ID)
		}
		// Current readiness and revision can contradict the release even
		// when a recording gap prevents comparing the original identities.
		if f.Reason = checkView(p.current, p.partition); f.Reason != "" {
			return f
		}
		if p.locked.ID == 0 {
			f.Reason = "missing original Pod identities at publication"
			if p.initialGap != 0 {
				f.Evidence = append(f.Evidence, p.initialGap)
				slices.Sort(f.Evidence)
				f.Verdict = history.Inconclusive
			}
			return f
		}
		if f.Reason = checkIdentities(p, &f); f.Reason == "" {
			f.Verdict = history.Pass
		}
	}
	return f
}

type publication struct {
	locked, current, latest history.Event
	partition               int32
	initialGap, gap         int
	evidence                []int
	retired                 map[string]int
}

func project(before []history.Event, attempt history.Event) (publication, string) {
	p := publication{partition: voters, retired: make(map[string]int)}
	latestPod := make(map[string]string)
	pending := make(map[int]bool)
	for _, e := range before {
		if e.Actor == history.Health {
			continue
		}
		p.observeGeneration(e, attempt.Subject)
		if e.Subject.MayReferTo(attempt.Subject) && (e.Kind == history.Gap ||
			e.Kind == history.Observed && e.Subject != attempt.Subject) {
			if p.locked.ID == 0 && p.partition == voters {
				p.initialGap = e.ID
			}
			if e.Process == attempt.Process {
				p.gap = e.ID
			}
			continue
		}
		if e.Subject.ClusterUID != attempt.Subject.ClusterUID {
			continue
		}
		if e.Subject != attempt.Subject {
			// A later publication in this cluster supersedes the earlier read.
			if e.Kind == history.Observed && e.Process == attempt.Process {
				p.current, p.gap = history.Event{}, 0
			}
			continue
		}
		switch e.Kind {
		case history.Observed:
			p.observePods(e, latestPod)
			// A stale status can be confirmed by a later read. It does
			// not establish the baseline for this publication.
			if p.locked.ID == 0 && p.partition == voters && checkView(e, voters) == "" {
				p.locked = e
				p.evidence = append(p.evidence, e.ID)
			}
			if e.Process == attempt.Process {
				p.current, p.gap = e, 0
			}
		case history.Attempted:
			pending[e.ID] = true
		case history.Committed, history.Rejected:
			p.evidence = append(p.evidence, e.ID)
			if !pending[e.Cause] {
				return p, "conflicting outcomes for one release"
			}
			delete(pending, e.Cause)
			// A conflict requires another read. A lost reply cannot undo a commit.
			p.current, p.gap = history.Event{}, 0
			if e.Kind == history.Committed {
				if e.Release.From != p.partition || e.Release.To != p.partition-1 {
					return p, "committed releases do not follow the locked partition"
				}
				p.partition = e.Release.To
			}
		}
	}
	if len(pending) != 0 {
		for id := range pending {
			p.evidence = append(p.evidence, id)
		}
		slices.Sort(p.evidence)
		return p, "an earlier release has no recorded outcome"
	}
	return p, ""
}

// A missing revision obscures readiness, but cannot undo a generation
// already observed for this exact cluster and StatefulSet.
func (p *publication) observeGeneration(e history.Event, target history.Subject) {
	if e.Kind == history.Observed && e.Subject.ClusterUID == target.ClusterUID &&
		e.Subject.SetUID == target.SetUID && e.View.SetGeneration > p.latest.View.SetGeneration {
		p.latest = e
	}
}

// A Pod can be replaced more than once while the partition is held.
// An earlier incarnation can never return.
func (p *publication) observePods(e history.Event, latestPod map[string]string) {
	for _, pod := range e.View.Pods {
		if pod.Name == "" || pod.UID == "" {
			continue
		}
		if prior := latestPod[pod.Name]; prior != "" && prior != pod.UID {
			p.retired[prior] = e.ID
		}
		latestPod[pod.Name] = pod.UID
	}
}

func checkView(e history.Event, partition int32) string {
	if e.View.SetGeneration <= 0 || e.View.ObservedGeneration != e.View.SetGeneration {
		return fmt.Sprintf("StatefulSet generation %d does not have a valid observed generation (got %d)",
			e.View.SetGeneration, e.View.ObservedGeneration)
	}
	pods := e.View.Pods
	if e.View.Partition != partition || !e.View.HasOrderedVoters() {
		return "the workload read does not confirm the partition and three voters in ordinal order"
	}
	uids := map[string]bool{}
	for i, pod := range pods {
		if pod.UID == "" || uids[pod.UID] {
			return fmt.Sprintf("missing or duplicate Pod identity at ordinal %d", i)
		}
		uids[pod.UID] = true
		if !pod.Ready || pod.Revision == "" {
			return fmt.Sprintf("Pod %s is not Ready or lacks a revision", pod.Name)
		}
		if i < int(partition) {
			if pod.Revision == e.Subject.Revision || pod.Revision != pods[0].Revision {
				return "protected voters must run one prior revision"
			}
		} else if pod.Revision != e.Subject.Revision {
			return fmt.Sprintf("released Pod %s has not adopted the publication", pod.Name)
		}
	}
	return ""
}

func checkIdentities(p publication, f *history.Finding) string {
	original := p.locked.View.Pods
	for i, pod := range p.current.View.Pods {
		if pod.Name != original[i].Name {
			return fmt.Sprintf("the voter name changed at ordinal %d", i)
		}
		if replaced := p.retired[pod.UID]; replaced != 0 {
			f.Evidence = append(f.Evidence, replaced)
			slices.Sort(f.Evidence)
			return fmt.Sprintf("Pod %s reuses a retired UID", pod.Name)
		}
		if i < int(p.partition) {
			if pod != original[i] {
				return fmt.Sprintf("protected Pod %s changed identity or revision", pod.Name)
			}
		} else if slices.ContainsFunc(original, func(old history.Pod) bool { return old.UID == pod.UID }) {
			return fmt.Sprintf("released Pod %s needs a new UID", pod.Name)
		}
	}
	return ""
}
