package membership

import (
	"fmt"
	"slices"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

// RemovalEvidence records one decision about the highest ordinal of a fixed
// voter pool. A restart loses the acknowledgement and the earlier observations.
type RemovalEvidence struct {
	Acknowledged string   // peer removed successfully in this pass
	Voters       []string // authenticated configuration
	Healthy      []string // authenticated Autopilot observations
	Gap          bool     // the recorder missed a possible observation
}

// CheckRemoval checks the membership prerequisite for a count-only decrement.
// Without a direct acknowledgement, the healthy survivors must account for
// every retained ordinal and a majority of the previous voter population.
func CheckRemoval(pool string, from int32, e RemovalEvidence) history.Verdict {
	if pool == "" || from < 2 {
		return history.Fail
	}
	remaining := from - 1
	if e.Acknowledged == fmt.Sprintf("%s-%d", pool, remaining) {
		return history.Pass
	}
	if e.Gap {
		return history.Inconclusive
	}
	if remaining < from/2+1 || len(e.Voters) != int(remaining) {
		return history.Fail
	}
	for i := range remaining {
		name := fmt.Sprintf("%s-%d", pool, i)
		if !slices.Contains(e.Voters, name) || !slices.Contains(e.Healthy, name) {
			return history.Fail
		}
	}
	return history.Pass
}
