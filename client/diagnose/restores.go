package diagnose

import (
	"slices"
	"strings"
	"time"

	"github.com/kubebao/openbao-operator/client/evidence"
)

type associatedRestore struct {
	value       evidence.Restore
	association evidence.Association
	holdMatch   bool
}

func evaluateRestores(input ClusterInput, policy Policy, coverage Coverage) (Coverage, []Finding) {
	coverage.State = CoverageNotRequested
	coverage.Reason = ReasonNotRequested
	coverage.Outcome = evidence.CollectionNotRequested
	if input.Restores == nil {
		return coverage, nil
	}
	read := input.Restores.Collection
	coverage.Outcome = read.Outcome
	if read.Outcome == evidence.CollectionNotRequested {
		return coverage, nil
	}
	coverage.State = CoverageInsufficient
	if reason := relatedTarget(input, policy); reason != ReasonNone {
		coverage.Reason = reason
		return coverage, nil
	}
	result := evaluation{state: CoverageEvaluated, reason: ReasonNone}
	if read.Outcome != evidence.CollectionComplete || input.Collection.Outcome != evidence.CollectionComplete {
		result.insufficient(ReasonScopeIncomplete)
	}
	if read.Scope.Selector != "" {
		result.insufficient(ReasonScopeRestricted)
	}
	if input.Observation.RestoreHold.State == evidence.ValueInvalid {
		result.insufficient(ReasonMissingField)
	}
	records, matches := restoreAssociations(input, policy, &result)
	boundHold := false
	for _, record := range records {
		if record.association.State != evidence.AssociationConfirmed {
			continue
		}
		held := record.holdMatch && matches == 1
		boundHold = boundHold || held
		restoreConcern(input, record, held, policy, &result)
	}
	if input.Observation.RestoreHold.State == evidence.ValueReported && !boundHold {
		result.insufficient(ReasonAssociation)
	}
	return result.apply(coverage)
}

func restoreAssociations(input ClusterInput, policy Policy, result *evaluation) ([]associatedRestore, int) {
	values := slices.Clone(input.Restores.Observations)
	slices.SortFunc(values, func(a, b evidence.Restore) int {
		return strings.Compare(a.Reference.Identity.UID, b.Reference.Identity.UID)
	})
	records := []associatedRestore{}
	matches := 0
	hold := input.Observation.RestoreHold
	for _, request := range values {
		if !fresh(request.Reference, input.Restores.Collection, policy) {
			result.insufficient(ReasonStaleEvidence)
			continue
		}
		association, err := evidence.AssociateRestore(*input.Observation, request)
		if err != nil {
			result.insufficient(ReasonAssociation)
			continue
		}
		match := holdMatches(hold, request)
		if match {
			matches++
		}
		if association.State != evidence.AssociationConfirmed && association.State != evidence.AssociationForeign {
			result.insufficient(ReasonAssociation)
		}
		records = append(records, associatedRestore{
			value:       request,
			association: association,
			holdMatch:   match,
		})
	}
	return records, matches
}

// holdMatches reports whether a reported restore hold names the request's UID or execution operation ID.
func holdMatches(hold evidence.Text, request evidence.Restore) bool {
	if hold.State != evidence.ValueReported {
		return false
	}
	if *hold.Value == request.Reference.Identity.UID {
		return true
	}
	operation := request.Execution.OperationID
	return operation.State == evidence.ValueReported && *hold.Value == *operation.Value
}

// reportedValue returns a reported text value, or "" for any other state.
func reportedValue(value evidence.Text) string {
	if value.State != evidence.ValueReported {
		return ""
	}
	return *value.Value
}

func knownRestorePhase(phase string) bool {
	switch phase {
	case "Pending", "Validating", "Running", "Completed", "Failed", "Unknown":
		return true
	default:
		return false
	}
}

func knownExecutionStage(stage string) bool {
	switch stage {
	case "Prepared", "Committed", "Created", "TerminalObserved", "FollowThroughComplete", "Unknown":
		return true
	default:
		return false
	}
}

// restoreFieldsKnown reports whether every field that restoreConcern reads is
// valid and, when reported, has a recognized value.
func restoreFieldsKnown(request evidence.Restore) bool {
	for _, state := range []evidence.ValueState{
		request.Execution.Stage.State,
		request.Target.Cleanup.State,
		request.Execution.TerminalResult.State,
		request.TargetLifecycle.State,
		request.CleanupAfterSeconds.State,
	} {
		if state == evidence.ValueInvalid {
			return false
		}
	}
	if !knownRestorePhase(reportedValue(request.Phase)) {
		return false
	}
	if request.Execution.State == evidence.ObjectReported && !knownExecutionStage(reportedValue(request.Execution.Stage)) {
		return false
	}
	switch reportedValue(request.Execution.TerminalResult) {
	case "", "Succeeded", "Failed":
	default:
		return false
	}
	switch reportedValue(request.Target.Cleanup) {
	case "", "Pending", "Complete", "Failed":
	default:
		return false
	}
	return true
}

func restoreConcern(input ClusterInput, record associatedRestore, held bool, policy Policy, result *evaluation) {
	request := record.value
	restoreTimes(request, result)
	if !restoreFieldsKnown(request) {
		result.insufficient(ReasonMissingField)
	}
	phase := reportedValue(request.Phase)
	if !knownRestorePhase(phase) {
		phase = ""
	}
	stage := reportedValue(request.Execution.Stage)
	if !knownExecutionStage(stage) {
		stage = ""
	}
	terminal := reportedValue(request.Execution.TerminalResult)
	cleanupFailed := reportedValue(request.Target.Cleanup) == "Failed"
	unsafe := phase == "Unknown" || phase == "Failed" || stage == "Unknown" || terminal == "Failed"
	var found *Finding
	switch {
	case held && phase == "Unknown" && stage == "Unknown" && disposableRetention(input, record, policy):
		found = restoreFinding(
			input,
			record,
			SeverityInfo,
			"The operator reports snapshot application on the UID-confirmed disposable target; "+
				"cleanup is pending within the configured retention period.",
		)
	case held && (unsafe || cleanupFailed):
		found = restoreFinding(
			input,
			record,
			SeverityError,
			"A UID-confirmed restore matching the reported hold requires recovery inspection.",
		)
	case policy.ReportHistoricalRestores && (unsafe || cleanupFailed):
		found = restoreFinding(input, record, SeverityWarning,
			"The operator records a restore outcome requiring investigation; this does not establish an active failure.")
	case phase == "Pending" || phase == "Validating" || phase == "Running":
		found = restoreFinding(
			input,
			record,
			SeverityInfo,
			"The UID-confirmed restore reports an in-progress phase; completion is not verified.",
		)
	}
	if found != nil {
		result.add(found)
	}
}

func disposableRetention(input ClusterInput, record associatedRestore, policy Policy) bool {
	request := record.value
	read := input.Restores.Collection
	if read.Outcome != evidence.CollectionComplete || read.Scope.Selector != "" {
		return false
	}
	if input.Collection.Outcome != evidence.CollectionComplete {
		return false
	}
	if reportedValue(request.TargetLifecycle) != "Disposable" {
		return false
	}
	if request.CleanupAfterSeconds.State != evidence.ValueReported || *request.CleanupAfterSeconds.Value <= 0 {
		return false
	}
	if request.Target.State != evidence.ObjectReported || reportedValue(request.Target.UID) != input.Subject.UID {
		return false
	}
	if request.Target.AppliedAt.State != evidence.ValueReported {
		return false
	}
	if reportedValue(request.Execution.TerminalResult) != "Succeeded" {
		return false
	}
	if request.AdministratorDisposition.State != evidence.ValueUnknown {
		return false
	}
	if request.Restart != evidence.ObjectAbsent && request.Restart != evidence.ObjectNull {
		return false
	}
	cleanup := request.Target.Cleanup
	if cleanup.State == evidence.ValueInvalid || cleanup.State == evidence.ValueReported && *cleanup.Value != "Pending" {
		return false
	}
	if !validRetentionTimes(request) {
		return false
	}
	deadline := request.Target.AppliedAt.Value.Add(time.Duration(*request.CleanupAfterSeconds.Value) * time.Second)
	return policy.ReferenceTime.Before(deadline)
}

func validRetentionTimes(request evidence.Restore) bool {
	read := *request.Reference.CollectedAt.Value
	for _, value := range restoreTimestamps(request) {
		if inconsistentTime(value, read) {
			return false
		}
	}
	if request.StartedAt.State == evidence.ValueReported && request.CompletedAt.State == evidence.ValueReported &&
		request.CompletedAt.Value.Before(*request.StartedAt.Value) {
		return false
	}
	for _, before := range []evidence.Timestamp{request.CreatedAt, request.StartedAt} {
		if before.State == evidence.ValueReported && request.Target.AppliedAt.Value.Before(*before.Value) {
			return false
		}
	}
	return true
}

// restoreTimestamps returns the producer timestamps of a restore request.
func restoreTimestamps(request evidence.Restore) []evidence.Timestamp {
	return []evidence.Timestamp{
		request.CreatedAt,
		request.StartedAt,
		request.CompletedAt,
		request.Target.AppliedAt,
		request.RestartCompletedAt,
	}
}

func restoreTimes(request evidence.Restore, result *evaluation) {
	for _, value := range restoreTimestamps(request) {
		if inconsistentTime(value, *request.Reference.CollectedAt.Value) {
			result.insufficient(ReasonTime)
		}
	}
	if request.StartedAt.State == evidence.ValueReported && request.CompletedAt.State == evidence.ValueReported &&
		request.CompletedAt.Value.Before(*request.StartedAt.Value) {
		result.insufficient(ReasonTime)
	}
}

func restoreFinding(input ClusterInput, record associatedRestore, severity Severity, summary string) *Finding {
	found := resourceFinding(
		record.value.Reference,
		RuleRestore,
		"",
		severity,
		summary,
		"status.phase",
		"status.execution.stage",
		"status.execution.operationID",
		"status.execution.terminalResult",
		"status.target.cleanup",
	)
	if severity == SeverityInfo && reportedValue(record.value.Phase) == "Unknown" {
		for _, field := range []string{"spec.targetLifecycle", "spec.cleanupAfterSeconds", "status.target.appliedAt"} {
			ref := record.value.Reference
			ref.Field = field
			found.References = append(found.References, ref)
		}
	}
	root := input.Observation.Reference
	root.Field = "metadata.uid"
	found.References = append(found.References, root)
	root.Field = "metadata.annotations[openbao.org/restore-hold]"
	found.References = append(found.References, root)
	ref := record.value.Reference
	if record.association.Basis == evidence.BasisRestoreOrigin {
		ref = root
	}
	ref.Field = string(record.association.Basis)
	found.References = append(found.References, ref)
	return found
}
