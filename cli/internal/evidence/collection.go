package evidence

import shared "github.com/kubebao/openbao-operator/client/evidence"

// ReadStep projects the same collection facts for live reports and archive validation.
func ReadStep(read shared.Collection, ref *shared.Reference) Step {
	step := Step{
		Resource: read.Scope.Resource, Namespace: read.Scope.Namespace, Name: read.Scope.Name, APIGroup: read.Scope.Group,
		Action: string(read.Scope.Action), Outcome: outcome(read.Outcome), CollectedAt: read.Interval.CompletedAt,
	}
	if read.Scope.Action == shared.ReadDiscovery {
		step.Action = "discover"
	}
	if ref != nil {
		step.UID = ref.Identity.UID
		if ref.ResourceVersion.Value != nil {
			step.ResourceVersion = *ref.ResourceVersion.Value
		}
	}
	return step
}

func VerificationStep(v shared.TargetVerification) Step {
	step := ReadStep(v.Read, v.After)
	step.Action = "verify_target"
	if v.After != nil {
		step.Generation = v.AfterGeneration.Value
	}
	return step
}

// DiagnosticResult keeps a change of identity distinct from missing evidence.
func DiagnosticResult(complete bool, state shared.VerificationState) string {
	switch state {
	case shared.VerificationDeleted:
		return "resource_deleted"
	case shared.VerificationReplaced:
		return "resource_replaced"
	case shared.VerificationChanged:
		return "target_changed"
	case shared.VerificationInsufficient:
		return "target_verification_incomplete"
	case shared.VerificationVerified:
		if complete {
			return "completed"
		}
	}
	return "incomplete"
}

func outcome(value shared.CollectionOutcome) string {
	switch value {
	case shared.CollectionComplete:
		return "collected"
	case shared.CollectionDenied:
		return "denied"
	case shared.CollectionDeleted:
		return "not_found"
	case shared.CollectionUnsupported:
		return "not_applicable"
	case shared.CollectionPageLimit, shared.CollectionSizeLimit:
		return "limit_reached"
	case shared.CollectionPaginationLoop:
		return "repeated_continue_token"
	default:
		return string(value)
	}
}
