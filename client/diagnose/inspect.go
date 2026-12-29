package diagnose

import (
	"time"

	"github.com/kubebao/openbao-operator/client/evidence"
)

// Status answers ordinary cluster reads. Available concerns readiness.
// VoterTemplateCurrent concerns publication, independent of availability.
// Missing identifies checks with insufficient observations.
type Status struct {
	Available            evidence.ConditionStatus
	VoterTemplateCurrent evidence.ConditionStatus
	Findings             []Finding
	Missing              []RuleID
}

// Inspect reads only facts on one cluster. Callers handle the collection
// outcome, including a failed page after an otherwise usable row.
func Inspect(c evidence.Cluster, at time.Time) (Status, error) {
	s := Status{Available: evidence.ConditionUnknown, VoterTemplateCurrent: evidence.ConditionUnknown}
	if err := c.Validate(); err != nil {
		return s, err
	}
	read := *c.Reference.CollectedAt.Value
	if at.Before(read) || at.Sub(read) > defaultMaxEvidenceAge {
		return s, evidence.At("reference.collectedAt", evidence.ErrInvalidEvidence)
	}
	s.VoterTemplateCurrent = templateState(c)
	for _, rule := range []RuleID{
		RuleGeneration, RuleAvailability, RuleSealed, RuleCondition, RuleController, RuleRestriction,
		RuleBackupFailed, RuleUpgrade, RuleRestoreTest,
	} {
		if rule == RuleRestoreTest && c.Backup.Configuration != evidence.ObjectReported {
			continue
		}
		result := evaluateCluster(c, rule, Policy{})
		if rule == RuleAvailability && result.state == CoverageEvaluated {
			s.Available = c.Conditions.Find("Available").Status
		}
		s.Findings = append(s.Findings, result.findings...)
		if result.state == CoverageInsufficient {
			s.Missing = append(s.Missing, rule)
		}
	}
	return s, nil
}

func templateState(c evidence.Cluster) evidence.ConditionStatus {
	cond := c.Conditions.Find("VoterTemplateCurrent")
	if c.Voters == nil || cond == nil || c.Acknowledgement() != evidence.GenerationCurrent ||
		cond.Acknowledgement(c.Generation) != evidence.GenerationCurrent ||
		inconsistentTime(cond.LastTransitionAt, *c.Reference.CollectedAt.Value) {
		return evidence.ConditionUnknown
	}
	desired, updated := c.DesiredReplicas.Value, c.Voters.UpdatedReplicas.Value
	if desired == nil || *desired == 0 || updated == nil || *updated > *desired ||
		(*updated == *desired) != (cond.Status == evidence.ConditionTrue) {
		return evidence.ConditionUnknown
	}
	return cond.Status
}

// AssessRecovery evaluates a single inventory row with its verification read
// and scoped restore collection. It shares all identity checks with replay.
func (p Policy) AssessRecovery(
	c evidence.Cluster,
	read evidence.Collection,
	verification evidence.TargetVerification,
	restores ResourceInput[evidence.Restore],
) (Report, error) {
	return Analyze(Capture{Clusters: []ClusterInput{{
		Subject: c.Reference.Identity, Observation: &c, Collection: read,
		Verification: &verification, Restores: &restores,
	}}}, p.ForCluster(c))
}
