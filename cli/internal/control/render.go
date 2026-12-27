package control

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
)

// TextOptions select the text layout.
type TextOptions struct {
	Width int
}

// action describes the requested change in operator terms.
type action struct {
	noun     string // "Pause", "Maintenance mode", "Rolling restart"
	field    string
	value    string
	observed string // what an observed assessment establishes
}

func controlAction(options Options) action {
	if options.Control == operations.ControlMaintenance {
		a := action{
			noun:  "Maintenance change",
			field: "spec.maintenance.enabled",
			value: strconv.FormatBool(options.Enabled),
		}
		a.observed = "Every managed StatefulSet and Pod has cleared the maintenance annotation."
		if options.Enabled {
			a.observed = "Every managed StatefulSet and Pod carries the maintenance annotation."
		}
		return a
	}
	if options.Enabled {
		return action{
			noun: "Pause", field: "spec.paused", value: "true",
			observed: "The operator acknowledged the pause (Available=Unknown, reason Paused). Jobs that already started may continue.",
		}
	}
	return action{
		noun: "Resume", field: "spec.paused", value: "false",
		observed: "The operator acknowledged that reconciliation resumed. Check cluster health separately.",
	}
}

// WriteText writes a human-readable result for pause, resume, and maintenance controls.
func WriteText(writer io.Writer, report Report, options Options, text TextOptions) error {
	a := controlAction(options)
	v := view{target: report.Target, text: text, action: a, result: report.ResultCode, submission: report.Submission}
	v.assessment = report.Assessment
	v.collection = report.Collection
	v.readOnly, v.requestFile = report.ReadOnly, report.RequestFile
	for _, warning := range report.Warnings {
		if warning == "maintenance_propagation_blocked_paused" {
			v.pausedWarning = true
		}
	}
	return v.write(writer, nil)
}

// WriteRestartText writes a human-readable result for a rolling restart request.
func WriteRestartText(writer io.Writer, report RestartReport, text TextOptions) error {
	a := action{
		noun: "Rolling restart", field: "spec.runtime.restartAt",
		observed: "Every managed StatefulSet and Pod runs with the requested restart marker and reports Ready. " +
			"This does not prove serving health or Raft quorum.",
	}
	if report.Plan != nil {
		a.value = report.Plan.RestartAt
	}
	v := view{
		target:      report.Target,
		text:        text,
		action:      a,
		result:      report.ResultCode,
		submission:  report.Submission,
		blockers:    report.Blockers,
		assessment:  report.Assessment,
		collection:  report.Collection,
		readOnly:    report.ReadOnly,
		requestFile: report.RequestFile,
	}
	extra := []render.Field{}
	if report.Strategy != nil {
		extra = append(extra, render.StrategyFields(report.Strategy.Requested, report.Strategy.Accepted)...)
	}
	if report.Assessment != nil {
		extra = append(extra,
			render.Field{Label: "Marker configured", Value: boolean(report.Assessment.Configured)},
			render.Field{Label: "Rollout converged", Value: boolean(report.Assessment.OperatorObserved)})
	}
	return v.write(writer, extra)
}

type view struct {
	blockers      []operations.RestartBlocker
	collection    []evidence.Step
	readOnly      bool
	requestFile   string
	target        evidence.Target
	text          TextOptions
	action        action
	result        string
	submission    *Result
	assessment    *operations.Assessment
	pausedWarning bool
}

func (v view) write(writer io.Writer, extra []render.Field) error {
	if v.text.Width <= 0 {
		v.text.Width = 100
	}
	tone, headline, notes, next := v.outcome()
	switch {
	case v.hasReason(operations.ReasonRestartStrategy):
		notes = append(
			[]string{"The StatefulSet update strategy blocks verification. Check spec.updateStrategy.type for OnDelete."},
			notes...)
	case waitingForRestartGeneration(v.assessment) && len(v.blockers) == 0:
		notes = append([]string{operations.RestartGenerationUnconfirmed.Summary()}, notes...)
	case v.hasReason(operations.ReasonRestartPartition):
		notes = append([]string{
			"A StatefulSet still has a positive rolling update partition. Wait for the operator to finish replacing Pods.",
			"Continue observing this restart. Do not submit a new restart or change the partition.",
		}, notes...)
	}
	for _, blocker := range v.blockers {
		notes = append(notes, blocker.Summary())
	}
	if v.action.field == "spec.maintenance.enabled" {
		notes = append(notes, "Maintenance does not grant permission to change workloads.")
	}
	if v.readOnly {
		notes = append(
			notes,
			"Read-only observation. The saved request records intent, not API acceptance or the cause of the current state.",
		)
	}
	if v.canContinue() {
		next = append([]step{{
			"Continue verification without submitting a change:",
			render.ClusterCommand(v.target, "observe", "--request-file", v.requestFile, "--wait"),
		}}, next...)
	}
	var b strings.Builder
	b.WriteString(render.Status(tone, headline) + "\n")
	if v.target.DeclaredTarget != "" {
		b.WriteString(render.Faint("  Target "+v.target.DeclaredTarget) + "\n")
	}
	if v.target.Context != "" {
		b.WriteString(render.Faint("  Context "+v.target.Context+" · namespace "+v.target.Namespace+" · "+
			orUnknown(v.target.APIGroup)) + "\n")
	}
	for _, note := range notes {
		b.WriteString(render.Wrap(note, v.text.Width, "  ") + "\n")
	}
	for _, s := range next {
		if s.command == "" {
			b.WriteString("  " + render.Next(s.text) + "\n")
		} else {
			b.WriteString(render.NextCommand(s.text, s.command, "  "))
		}
	}
	fields := []render.Field{{Label: "Cluster", Value: "OpenBaoCluster " + v.target.Namespace + "/" + v.target.Name +
		render.Faint(" · "+orUnknown(v.target.APIGroup))}}
	if v.requestFile != "" {
		fields = append(fields, render.Field{Label: "Request file", Value: evidence.Clean(v.requestFile)})
	}
	if v.action.value != "" {
		fields = append(fields, render.Field{Label: "Change", Value: v.action.field + " = " + v.action.value})
	}
	if v.submission != nil {
		fields = append(fields, render.Field{Label: "Submission", Value: submission(v.submission.Outcome)})
	}
	switch {
	case v.assessment != nil:
		value := assessmentState(v.assessment.State)
		if reasons := Reasons(v.assessment); reasons != "" {
			value += render.Faint(" · " + reasons)
		}
		fields = append(fields, render.Field{Label: "Observation", Value: value})
	case v.result == "accepted":
		fields = append(fields, render.Field{Label: "Observation", Value: render.Faint("not requested")})
	}
	fields = append(fields, extra...)
	b.WriteString("\n" + render.Fields(fields, "  "))
	if table := render.CollectionTable(v.collection, false, "  "); table != "" {
		b.WriteString("\n" + render.Heading("Collection problems") + "\n" + table)
	}
	if _, err := io.WriteString(writer, b.String()); err != nil {
		return fmt.Errorf("write control result: %w", err)
	}
	return nil
}

func (v view) canContinue() bool {
	if v.requestFile == "" {
		return false
	}
	switch v.result {
	case "observed", "invalid_request_target", "resource_deleted", "resource_replaced":
		return false
	}
	return v.readOnly || v.submission.canObserve()
}

// step is a suggested next action, optionally with a command to copy.
type step struct {
	text    string
	command string
}

// outcome maps result codes to a verdict, explanation, and next steps. Codes remain in JSON.
func (v view) outcome() (render.Tone, string, []string, []step) {
	if v.readOnly {
		return v.observationOutcome()
	}
	name, a := v.target.Name, v.action
	status := step{"Check the current state:", v.statusCommand()}
	resume := step{text: "Review the pause before requesting a separate resume. Maintenance never resumes reconciliation."}
	switch v.result {
	case "dry_run_accepted":
		return render.Good, "Dry run: the API server would accept " + a.field + " = " + a.value,
			[]string{"Nothing was changed."}, nil
	case "accepted":
		notes := []string{"The API server accepted the change. The operator's response was not checked."}
		next := []step{{"Check the current state:", v.statusCommand()}}
		if v.pausedWarning {
			notes = append(
				notes,
				render.Paint(render.Warn, "Reconciliation is paused, so the operator cannot apply maintenance until it resumes."),
			)
			next = []step{resume}
		}
		return render.Good, a.noun + " requested for " + name, notes, next
	case "observed":
		notes := []string{a.observed}
		if v.submission != nil && v.submission.Outcome == OutcomeUnknown {
			notes = append(notes, "The original submission outcome remains unknown. Later evidence shows the requested state.")
		}
		return render.Good, a.noun + " confirmed for " + name, notes, nil
	case "observation_blocked":
		notes := []string{"A restriction blocks the operator. Later evidence does not confirm the requested state."}
		next := []step{{"Find the blocking restriction:", v.statusCommand()}}
		if v.pausedWarning || v.hasReason(operations.ReasonPaused) {
			notes = append(notes, "Reconciliation is paused.")
			next = []step{resume}
		}
		return render.Warn, a.noun + " requested for " + name + ", but not yet applied", notes, next
	case "wait_incomplete":
		return render.Unknown, "Stopped waiting before the operator confirmed the change",
			[]string{"Verification timed out or was interrupted. The request was not retried or undone."},
			[]step{{"Check progress:", v.statusCommand()}}
	case "observation_incomplete":
		return render.Unknown, "The requested state is not confirmed",
			[]string{"A required read failed. The request was not retried."}, []step{status}
	case "assessment_incomplete":
		return render.Unknown, "The result could not be assessed",
			[]string{"Later evidence was incomplete, so the operator's response is unknown. The request was not retried."},
			[]step{status}
	case "unknown":
		if v.submission != nil && v.submission.DryRun {
			return render.Unknown, "Dry run outcome unknown",
				[]string{"The server response did not confirm validation. No persistent change was requested."}, nil
		}
		return render.Unknown, "Submission outcome unknown",
			[]string{"The request may or may not have been applied. It was not retried."},
			[]step{{"Check the current state without submitting another request:", v.statusCommand()}}
	case "denied":
		return render.Bad, a.noun + " denied by the API server",
			[]string{"Check get and patch access for this cluster and ask the platform owner to review admission policy."}, []step{status}
	case "conflict":
		return render.Bad, "Not applied: the cluster changed after it was read",
			[]string{"The request was guarded by UID, resource version, and generation, and was not retried."},
			[]step{status}
	case "invalid":
		notes := []string{"Check the request and validation rules. The request was not retried."}
		if v.submission != nil && v.submission.StatusCode == http.StatusUnprocessableEntity {
			notes = []string{
				"HTTP 422 can mean that validation rejected the object or that a concurrent change failed a patch test.",
				"Admission can check existing fields. Ask the platform owner to review the policy. The request was not retried.",
			}
		}
		return render.Bad, "Rejected by the API server as invalid", notes, []step{status}
	case "rate_limited":
		return render.Bad, "Rate limited by the API server", []string{"The request was not retried."},
			[]step{{text: "Check the request and cluster state before deciding how to proceed."}}
	case "not_submitted":
		return render.Unknown, "Request not submitted", []string{"The request was cancelled before it was sent."}, nil
	case "restart_blocked":
		return render.Bad, "Restart not submitted", nil, []step{{"Inspect the current restrictions:", v.statusCommand()}}
	case "invalid_control_evidence", "invalid_restart_evidence":
		return render.Bad, "Not submitted: the cluster evidence is not safe to act on",
			[]string{"The cluster is being deleted, has unacknowledged changes, or reports fields kubebao cannot interpret."},
			[]step{status}
	case "request_not_saved":
		return render.Bad, "Not submitted: the original request could not be saved",
			[]string{"Choose a new writable --request-file path. Nothing was submitted."}, nil
	case "invalid_control_request", "invalid_restart_request":
		return render.Bad, "Not submitted: the request could not be built", nil, nil
	default:
		if v.submission == nil {
			notes := []string{"OpenBaoCluster " + name + " " + render.TargetResult(v.result) + ". Nothing was submitted."}
			var next []step
			if v.result == "not_found" {
				next = []step{{"Check the namespace and context, or list clusters:", render.ClusterCommand(v.target, "list")}}
			}
			return render.Bad, "Could not read the cluster", notes, next
		}
		return render.Unknown, "Result: " + render.Humanize(v.result), nil, []step{status}
	}
}

func (v view) observationOutcome() (render.Tone, string, []string, []step) {
	status := []step{{"Check the current state:", v.statusCommand()}}
	switch v.result {
	case "observed":
		return render.Good, v.action.noun + " confirmed for " + v.target.Name, []string{v.action.observed}, nil
	case "observation_blocked":
		return render.Warn, "Observation blocked", []string{"A restriction prevents confirmation of the saved request."}, status
	case "observation_incomplete":
		return render.Unknown, "Requested state is not confirmed", []string{
			"The assessment is pending or evidence is insufficient.",
		}, status
	case "wait_incomplete":
		return render.Unknown, "Stopped waiting before confirmation", []string{"The wait timed out or was interrupted."}, status
	case "invalid_request_target":
		return render.Bad, "Saved request does not match the selected target",
			[]string{"Check the kubeconfig cluster, API endpoint, namespace, and API group. No target was read."}, nil
	default:
		return render.Unknown, "Observation incomplete",
			[]string{"The requested state could not be assessed: " + render.Humanize(v.result) + "."}, status
	}
}

func (v view) hasReason(reason operations.AssessmentReason) bool {
	if v.assessment == nil {
		return false
	}
	for _, r := range v.assessment.Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

// statusCommand builds a follow-up for the same local connection and selected API group.
func (v view) statusCommand() string {
	return render.ClusterCommand(v.target, "status", v.target.Name)
}

func submission(outcome Outcome) string {
	switch outcome {
	case OutcomeAccepted:
		return render.Paint(render.Good, "accepted by the API server")
	case OutcomeDryRunAccepted:
		return render.Paint(render.Good, "accepted in dry run, not persisted")
	case OutcomeUnknown:
		return render.Paint(render.Unknown, "outcome unknown, not retried")
	case OutcomeNotSubmitted:
		return render.Paint(render.Unknown, "not submitted")
	default:
		return render.Paint(render.Bad, render.Humanize(string(outcome)))
	}
}

func assessmentState(state operations.AssessmentState) string {
	switch state {
	case operations.AssessmentObserved:
		return render.Paint(render.Good, "confirmed by later evidence")
	case operations.AssessmentPending:
		return render.Paint(render.Warn, "pending")
	case operations.AssessmentBlocked:
		return render.Paint(render.Bad, "blocked")
	default:
		return render.Paint(render.Unknown, "not enough evidence")
	}
}

// An unacknowledged cluster generation triggers the restart guard itself.
// An insufficient assessment with only this pair does not establish a separate restriction.
func waitingForRestartGeneration(a *operations.Assessment) bool {
	return a != nil && a.State == operations.AssessmentInsufficient && len(a.Reasons) == 2 &&
		slices.Contains(a.Reasons, operations.ReasonGeneration) && slices.Contains(a.Reasons, operations.ReasonRestartBlocked)
}

// OrderedReasons ranks specific report reasons without changing the saved assessment.
func OrderedReasons(a *operations.Assessment) []operations.AssessmentReason {
	if waitingForRestartGeneration(a) {
		return []operations.AssessmentReason{operations.ReasonGeneration}
	}
	order := func(r operations.AssessmentReason) int {
		switch r {
		case operations.ReasonTargetChanged, operations.ReasonTargetDeleting,
			operations.ReasonRestartBlocked, operations.ReasonRestartStrategy, operations.ReasonPaused:
			return 0
		case operations.ReasonRestartPartition:
			return 2
		case operations.ReasonRestartMarker, operations.ReasonRolloutRevision, operations.ReasonRolloutReadiness:
			return 3
		default:
			return 1
		}
	}
	ordered := slices.Clone(a.Reasons)
	slices.SortStableFunc(ordered, func(a, b operations.AssessmentReason) int { return cmp.Compare(order(a), order(b)) })
	return ordered
}

// Reasons explains assessment reasons in a sentence fragment.
func Reasons(a *operations.Assessment) string {
	phrases := make([]string, 0, len(a.Reasons))
	for _, reason := range OrderedReasons(a) {
		phrases = append(phrases, reasonPhrase(reason))
	}
	return strings.Join(phrases, "; ")
}

func reasonPhrase(reason operations.AssessmentReason) string {
	switch reason {
	case operations.ReasonTargetChanged:
		return "the cluster changed"
	case operations.ReasonTargetDeleting:
		return "the cluster is being deleted"
	case operations.ReasonStaleEvidence:
		return "evidence is stale"
	case operations.ReasonInconsistentTime:
		return "reported times are inconsistent"
	case operations.ReasonMissingField:
		return "a required field is not reported"
	case operations.ReasonInvalidField:
		return "a field cannot be interpreted"
	case operations.ReasonGeneration:
		return "the operator has not observed the change yet"
	case operations.ReasonNotConfigured:
		return "the requested value is not configured"
	case operations.ReasonPauseCondition:
		return "the pause condition is not confirmed"
	case operations.ReasonPaused:
		return "reconciliation is paused"
	case operations.ReasonReadNotRequested, operations.ReasonReadIncomplete:
		return "workload reads are incomplete"
	case operations.ReasonScopeRestricted:
		return "the read scope was restricted"
	case operations.ReasonTargetUnverified:
		return "the cluster could not be verified again"
	case operations.ReasonAssociation:
		return "workload ownership is unconfirmed"
	case operations.ReasonAnnotationPending:
		return "maintenance annotations are still propagating"
	case operations.ReasonWorkloadMissing:
		return "an expected workload is missing"
	case operations.ReasonWorkloadDeleting:
		return "a workload is being deleted"
	case operations.ReasonTopologyUnconfirmed, operations.ReasonTopologyAmbiguous:
		return "the workload topology is unconfirmed"
	case operations.ReasonTopologyConflict:
		return "the workload topology conflicts"
	case operations.ReasonRestartBlocked:
		return "a restriction blocks the restart"
	case operations.ReasonRestartStrategy:
		return "the StatefulSet update strategy does not support a rolling restart"
	case operations.ReasonRestartPartition:
		return "the rolling update partition has not cleared"
	case operations.ReasonRestartMarker:
		return "the restart marker has not reached every workload"
	case operations.ReasonRolloutRevision:
		return "the rollout is still replacing Pods"
	case operations.ReasonRolloutReadiness:
		return "replaced Pods are not Ready yet"
	default:
		return render.Humanize(string(reason))
	}
}

func boolean(value shared.Boolean) string {
	if value.State == shared.ValueReported && value.Value != nil {
		if *value.Value {
			return render.Paint(render.Good, "yes")
		}
		return render.Paint(render.Warn, "no")
	}
	if value.State == "" || value.State == shared.ValueReported {
		return render.Paint(render.Unknown, "unknown")
	}
	return render.Paint(render.Unknown, render.Humanize(string(value.State)))
}

func orUnknown(value string) string {
	if value == "" {
		return "API group unknown"
	}
	return value
}
