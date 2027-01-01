// Package lifecycle combines independent evidence for a specific action. It
// never participates in choosing the action a real reconciler will take.
package lifecycle

import (
	"fmt"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/membership"
	"github.com/kubebao/openbao-operator/test/lifecycle/workload"
)

// AssessRelease checks a proposed ordinary release against the prefix visible
// before submission. An upgrade has additional obligations outside this scope.
func AssessRelease(before []history.Event, attempt history.Event) []history.Finding {
	return []history.Finding{
		workload.CheckRelease(before, attempt),
		membership.CheckRelease(before, attempt),
	}
}

// CheckReleases checks attempts, including rejected writes. It does not imply
// that the schedule exercised a particular fault or that the rollout finished.
func CheckReleases(trace history.Trace) ([]history.Finding, error) {
	if err := trace.Validate(); err != nil {
		return nil, fmt.Errorf("check releases: %w", err)
	}
	var findings []history.Finding
	for i, e := range trace.Events {
		if e.Kind == history.Attempted {
			findings = append(findings, AssessRelease(trace.Events[:i], e)...)
		}
	}
	return findings, nil
}

// Verdict keeps a demonstrated violation even if a different rule lacks
// evidence. An empty set of checks cannot establish safety.
func Verdict(findings []history.Finding) history.Verdict {
	verdict := history.Pass
	if len(findings) == 0 {
		return history.Inconclusive
	}
	for _, f := range findings {
		switch f.Verdict {
		case history.Fail:
			return history.Fail
		case history.Pass:
		default:
			verdict = history.Inconclusive
		}
	}
	return verdict
}
