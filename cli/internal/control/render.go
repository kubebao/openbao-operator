package control

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	shared "github.com/kubebao/openbao-operator/client/evidence"
	"github.com/kubebao/openbao-operator/client/operations"
)

// TextOptions select the text layout.
type TextOptions struct {
	Width int
}

// action describes the requested change in operator terms.
type action struct {
	noun string // "Pause", "Maintenance mode", "Rolling restart"

	field    string
	value    string
	observed string // what an observed assessment establishes
}

func controlAction(options Options) action {
	if options.Control == operations.ControlMaintenance {
		a := action{
			noun: "Maintenance mode",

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
		observed: "The operator acknowledged that reconciliation resumed. The cluster can still be unhealthy; check its status.",
	}
}

// WriteText writes a human-readable result for pause, resume, and maintenance controls.
func WriteText(writer io.Writer, report Report, options Options, text TextOptions) error {
	a := controlAction(options)
	v := view{target: report.Target, text: text, action: a, result: report.ResultCode}
	v.assessment = report.Assessment
	v.collection = report.Collection
	v.readOnly, v.requestFile = report.ReadOnly, report.RequestFile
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
		target: report.Target,
		text:   text,
		action: a,
		result: report.ResultCode,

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
	blockers    []operations.RestartBlocker
	collection  []evidence.Step
	readOnly    bool
	requestFile string
	target      evidence.Target
	text        TextOptions
	action      action
	result      string

	assessment *operations.Assessment
}

func (v view) write(writer io.Writer, extra []render.Field) error {
	if v.text.Width <= 0 {
		v.text.Width = 100
	}
	tone, headline, notes, next := v.observationOutcome()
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
	if v.assessment != nil {
		value := assessmentState(v.assessment.State)
		if reasons := Reasons(v.assessment); reasons != "" {
			value += render.Faint(" · " + reasons)
		}
		fields = append(fields, render.Field{Label: "Observation", Value: value})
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
	return true
}

// step is a suggested next action, optionally with a command to copy.
type step struct {
	text    string
	command string
}

// outcome maps result codes to a verdict, explanation, and next steps. Codes remain in JSON.
func (v view) observationOutcome() (render.Tone, string, []string, []step) {
	status := []step{{"Check the current state:", v.command("status")}}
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

// command builds a follow-up for the same local connection and selected API group.
func (v view) command(base string) string {
	return render.ClusterCommand(v.target, base, v.target.Name)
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
