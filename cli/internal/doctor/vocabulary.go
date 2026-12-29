package doctor

import (
	"strings"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/client/diagnose"
)

// CoverageState explains a rule coverage state.
func CoverageState(state string) string {
	switch state {
	case string(diagnose.CoverageEvaluated):
		return "evaluated"
	case string(diagnose.CoverageNotApplicable):
		return "not applicable"
	case string(diagnose.CoverageExcluded):
		return "not selected"
	case string(diagnose.CoverageNotRequested):
		return "not requested"
	case "insufficient_evidence":
		return "not enough evidence"
	default:
		return ui.Humanize(state)
	}
}

// MissingReason explains why a rule could not be evaluated.
func MissingReason(reason string) string {
	switch diagnose.CoverageReason(reason) {
	case diagnose.ReasonScopeIncomplete:
		return "a required read was incomplete"
	case diagnose.ReasonMissingObservation:
		return "the resource was not observed"
	case diagnose.ReasonStaleEvidence:
		return "evidence is stale"
	case diagnose.ReasonMissingField:
		return "a required field is not reported"
	case diagnose.ReasonGeneration:
		return "the operator has not acknowledged the current generation"
	case diagnose.ReasonTime:
		return "reported times are inconsistent"
	case diagnose.ReasonNotConfigured:
		return "the feature is not configured"
	case diagnose.ReasonHigherPriority:
		return "a more severe backup signal applies"
	case diagnose.ReasonVerification:
		return "the cluster could not be verified again after collection"
	case diagnose.ReasonAssociation:
		return "ownership of a related resource is unconfirmed"
	case diagnose.ReasonScopeRestricted:
		return "the read scope was restricted"
	case diagnose.ReasonExcluded:
		return "the rule was not selected"
	case diagnose.ReasonNotRequested:
		return "the evidence was not requested"
	default:
		return ui.Humanize(reason)
	}
}

// MissingReasons joins reasons in a sentence fragment.
func MissingReasons(reasons []string) string {
	phrases := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		phrases = append(phrases, MissingReason(reason))
	}
	return strings.Join(phrases, "; ")
}
