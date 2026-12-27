package diagnose

import "github.com/kubebao/openbao-operator/client/evidence"

// Requirement identifies one assertion about an observed target.
type Requirement string

const (
	// RequireAvailable checks the current Available condition.
	RequireAvailable Requirement = "available"
	// RequireLatestBackupTested checks the last completed test against the latest snapshot digest.
	RequireLatestBackupTested Requirement = "latest-backup-tested"
)

// RequirementState distinguishes success, failure and unresolved evidence.
type RequirementState string

const (
	// Satisfied means the evidence establishes the requested claim.
	Satisfied RequirementState = "satisfied"
	// Unmet means the evidence contradicts the requested claim.
	Unmet RequirementState = "unmet"
	// Incomplete means the evidence cannot establish or disprove the claim.
	Incomplete RequirementState = "incomplete"
)

// RequirementResult retains independent findings when another fact is unavailable.
// Retryable permits another read of the same pinned revision within the caller's deadline.
type RequirementResult struct {
	Requirement Requirement      `json:"requirement"`
	State       RequirementState `json:"state"`
	Reason      string           `json:"reason"`
	Retryable   bool             `json:"retryable"`
	Findings    []Finding        `json:"findings"`
	Missing     []string         `json:"missing"`

	SnapshotComparison SnapshotComparison `json:"snapshotComparison,omitempty"`
}

func requirementResult(requirement Requirement) RequirementResult {
	return RequirementResult{Requirement: requirement, State: Incomplete, Findings: []Finding{}, Missing: []string{}}
}

func (r RequirementResult) incomplete(reason string, retryable bool) RequirementResult {
	r.State, r.Reason, r.Retryable = Incomplete, reason, retryable
	r.Missing = append(r.Missing, reason)
	return r
}

func (r RequirementResult) decided(satisfied bool, reason string) RequirementResult {
	r.State, r.Reason, r.Retryable = Unmet, reason, !satisfied
	if satisfied {
		r.State = Satisfied
	}
	return r
}

// CheckCluster evaluates one successfully collected, selected OpenBaoCluster.
// Callers enforce the read outcome and preserve UID and revision pins across observations.
// Neither check makes a serving-health, recovery or snapshot-age guarantee.
func CheckCluster(cluster evidence.Cluster, requirement Requirement) RequirementResult {
	if requirement != RequireAvailable && requirement != RequireLatestBackupTested {
		return requirementResult("").incomplete("unsupported_requirement", false)
	}
	result := requirementResult(requirement)
	if requirement == RequireLatestBackupTested {
		result.SnapshotComparison = SnapshotUnknown
	}
	ref := cluster.Reference
	if cluster.Validate() != nil || ref.Identity.Namespace == "" ||
		(ref.APIVersion != "kubebao.org/v1alpha1" && ref.APIVersion != "openbao.org/v1alpha1") {
		return result.incomplete("cluster_invalid", false)
	}
	if requirement == RequireAvailable {
		return checkAvailable(cluster, result)
	}
	return checkLatestBackup(cluster, result)
}

func checkAvailable(cluster evidence.Cluster, result RequirementResult) RequirementResult {
	if state := cluster.Acknowledgement(); state != evidence.GenerationCurrent {
		result.Findings = append(result.Findings, generation(cluster).findings...)
		return result.incomplete("cluster_generation_unconfirmed", canWaitForGeneration(cluster.Generation, cluster.ObservedGeneration))
	}
	condition := reportedCondition(cluster, "Available")
	if condition == nil {
		return result.incomplete("available_missing", cluster.Conditions.State != evidence.ValueInvalid)
	}
	if state := condition.Acknowledgement(cluster.Generation); state != evidence.GenerationCurrent {
		return result.incomplete("available_generation_unconfirmed", canWaitForGeneration(cluster.Generation, condition.ObservedGeneration))
	}
	if condition.Status == evidence.ConditionUnknown {
		return result.incomplete("available_unknown", true)
	}
	evaluation := availability(cluster)
	result.Findings = append(result.Findings, evaluation.findings...)
	if evaluation.state != CoverageEvaluated {
		return result.incomplete("available_time_inconsistent", false)
	}
	if condition.Status == evidence.ConditionTrue {
		return result.decided(true, "available")
	}
	return result.decided(false, "unavailable")
}

// A wait needs a fixed, positive revision. An absent acknowledgement can arrive
// later, but an invalid or future value does not describe progress on that revision.
func canWaitForGeneration(generation, observed evidence.Integer) bool {
	return generation.State == evidence.ValueReported && generation.Value != nil && *generation.Value > 0 &&
		(observed.State == evidence.ValueUnknown || observed.State == evidence.ValueReported) && observed.Validate() == nil &&
		evidence.CompareGeneration(generation.Value, observed.Value) != evidence.GenerationInconsistent
}

func checkLatestBackup(cluster evidence.Cluster, result RequirementResult) RequirementResult {
	backup := cluster.Backup
	test := backup.RestoreTest
	// A new active reservation is independent of the last retained result.
	result.SnapshotComparison = CompareSnapshotDigests(backup.SnapshotDigest, test.SnapshotDigest)
	outcome := reportedValue(test.LastOutcome)
	if outcome == "Failed" {
		result.Findings = append(result.Findings, *finding(cluster, RuleRestoreTest, SeverityWarning,
			"The last completed restore test failed.", "status.backup.restoreTest.last.outcome"))
	}
	if result.SnapshotComparison == SnapshotDifferent {
		result.Findings = append(result.Findings, *finding(cluster, RuleBackupMismatch, SeverityWarning,
			"The last completed restore test used a different snapshot.",
			"status.backup.latestSnapshot.digest", "status.backup.restoreTest.last.digest"))
	}
	if result.SnapshotComparison == SnapshotUnknown {
		latest := reportedValue(backup.SnapshotDigest)
		if !evidence.ValidSnapshotDigest(latest) {
			return result.incomplete("latest_digest_unconfirmed", false)
		}
		return result.incomplete("tested_digest_unconfirmed", test.SnapshotDigest.State == evidence.ValueUnknown)
	}
	if test.Last != evidence.ObjectReported || (outcome != "Passed" && outcome != "Failed") {
		return result.incomplete("restore_test_outcome_unconfirmed", test.LastOutcome.State == evidence.ValueUnknown)
	}
	if inconsistentTime(test.FinishedAt, *cluster.Reference.CollectedAt.Value) ||
		inconsistentTime(backup.LastSuccessAt, *cluster.Reference.CollectedAt.Value) {
		return result.incomplete("backup_time_inconsistent", false)
	}
	if outcome == "Failed" {
		return result.decided(false, "restore_test_failed")
	}
	if result.SnapshotComparison == SnapshotDifferent {
		return result.decided(false, "snapshot_mismatch")
	}
	return result.decided(true, "latest_backup_tested")
}
