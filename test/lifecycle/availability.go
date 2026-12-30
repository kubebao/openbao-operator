package lifecycle

import (
	"fmt"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/workload"
)

// VoterReport contains the two independent public counts and conditions.
// Conditions use the Kubernetes values True, False and Unknown.
type VoterReport struct {
	Ready, Updated             *int32
	Available, TemplateCurrent string
}

// CheckVoterStatus compares one Health report with a quiescent observation.
// A missing recording is inconclusive. An observed incomplete inventory
// requires unknown status. Availability grants no permission to disrupt.
func CheckVoterStatus(id int, observed *workload.ServingPool, report VoterReport) []history.Finding {
	ready := history.Finding{Rule: "AvailabilityUsesServingPool", Attempt: id, Verdict: history.Inconclusive}
	updated := history.Finding{Rule: "AdoptionMatchesRequest", Attempt: id, Verdict: history.Inconclusive}
	if observed == nil {
		ready.Reason = "missing serving observation"
		updated.Reason = ready.Reason
		return []history.Finding{ready, updated}
	}
	known, adopted := observed.Counts()
	check := func(f history.Finding, count *int32, condition string, want *int32) history.Finding {
		f.Verdict = history.Fail
		switch {
		case want == nil:
			if count != nil || condition != "Unknown" {
				f.Reason = "unverified count must be omitted with condition Unknown"
				return f
			}
		case count == nil || *count != *want:
			f.Reason = fmt.Sprintf("expected %d of %d serving voters", *want, observed.Replicas)
			return f
		case *want == observed.Replicas && condition != "True" || *want < observed.Replicas && condition != "False":
			f.Reason = fmt.Sprintf("condition %q contradicts %d of %d serving voters", condition, *want, observed.Replicas)
			return f
		}
		f.Verdict = history.Pass
		return f
	}
	return []history.Finding{check(ready, report.Ready, report.Available, known),
		check(updated, report.Updated, report.TemplateCurrent, adopted)}
}
