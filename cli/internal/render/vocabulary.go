package render

import (
	"strings"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// TargetResult explains a collection result code for the selected cluster. Codes stay in JSON;
// text output uses these phrases. Unknown codes fall back to a readable form of the code.
func TargetResult(code string) string {
	switch code {
	case "completed":
		return "was read completely"
	case "not_found":
		return "was not found"
	case "ambiguous_api_group":
		return "is served by both kubebao.org and openbao.org; choose one with --api-group"
	case "incomplete":
		return "could not be read completely"
	case "resource_deleted":
		return "was deleted during collection"
	case "resource_replaced":
		return "was replaced by a resource with a different UID"
	case "target_changed":
		return "changed during collection"
	case "target_verification_incomplete":
		return "could not be verified again after collection"
	case "invalid_resource":
		return "reports fields kubebao cannot interpret"
	case "invalid_input":
		return "could not be selected because the input is invalid"
	default:
		return "returned " + ui.Humanize(code)
	}
}

// CollectionOutcome explains the outcome of one read.
func CollectionOutcome(outcome string) string {
	switch outcome {
	case "collected", "complete":
		return "read"
	case "denied":
		return "permission denied"
	case "not_found":
		return "not found"
	case "not_applicable":
		return "API not served"
	case "limit_reached":
		return "stopped at a size or page limit"
	case "repeated_continue_token":
		return "stopped: the API server repeated a page"
	case "timeout":
		return "timed out"
	case "cancelled":
		return "cancelled"
	case "rate_limited":
		return "rate limited by the API server"
	case "expired":
		return "list expired before it finished"
	case "partial":
		return "partially read"
	case "invalid":
		return "response could not be interpreted"
	case "failed":
		return "request failed"
	default:
		return ui.Humanize(outcome)
	}
}

// CollectionTone classifies a read outcome.
func CollectionTone(outcome string) ui.Tone {
	switch outcome {
	case "collected", "complete", "not_applicable", "not_found":
		return ui.Good
	case "denied", "invalid", "failed":
		return ui.Bad
	default:
		return ui.Warn
	}
}

// CollectionProblem reports whether a read outcome limits the evidence.
func CollectionProblem(outcome string) bool {
	return outcome != "collected" && outcome != "not_applicable" && outcome != "not_found"
}

// CollectionTable renders read steps. With all false, only problem steps appear.
func CollectionTable(steps []evidence.Step, all bool, indent string) string {
	return CollectionInventory(steps, all, indent, 0)
}

// CollectionInventory stacks the collection steps if their table exceeds width.
func CollectionInventory(steps []evidence.Step, all bool, indent string, width int) string {
	rows := [][]string{}
	for _, step := range steps {
		if !all && !CollectionProblem(step.Outcome) {
			continue
		}
		rows = append(rows, []string{
			Resource(step.APIGroup, step.Resource),
			ui.Humanize(step.Action),
			ui.Symbol(CollectionTone(step.Outcome)) + " " + CollectionOutcome(step.Outcome),
		})
	}
	table := ui.Table([]string{"RESOURCE", "ACTION", "RESULT"}, rows, indent)
	if width <= 0 || ui.Width(table) <= width {
		return table
	}
	var b strings.Builder
	for _, row := range rows {
		b.WriteString(ui.Indent(ui.Parts(width-ui.Width(indent), row...), indent) + "\n")
	}
	return b.String()
}

// Resource names a resource type with its API group, using "core" for the empty group.
func Resource(group, resource string) string {
	switch {
	case resource == "" && group == "":
		return "core"
	case resource == "":
		return group
	case group == "":
		return resource
	default:
		return resource + "." + group
	}
}

// Since describes the age of a reported time relative to reference, such as "3h ago".
// Missing or future values return an empty string.
func Since(at shared.Timestamp, reference time.Time) string {
	if at.Value == nil || reference.IsZero() || at.Value.After(reference) {
		return ""
	}
	return ui.Duration(reference.Sub(*at.Value)) + " ago"
}

// Timestamp shows a reported time with its age relative to reference when known.
func Timestamp(at shared.Timestamp, reference time.Time) string {
	if at.Value == nil {
		return "not reported"
	}
	value := evidence.FormatTime(at)
	if age := Since(at, reference); age != "" {
		return value + " " + ui.Faint("("+age+")")
	}
	return value
}

// TargetHeading makes the selected API and Kubernetes context visible on the first screen.
func TargetHeading(kind string, target evidence.Target) string {
	parts := []string{"namespace " + target.Namespace}
	if target.DeclaredTarget != "" {
		parts = append(parts, "target "+target.DeclaredTarget)
	}
	if target.Context != "" {
		parts = append(parts, "context "+target.Context)
	}
	if target.APIGroup != "" {
		parts = append(parts, target.APIGroup)
	}
	return kind + " " + ui.Bold(target.Name) + "  " + ui.Faint(strings.Join(parts, " · "))
}

// StrategyFields keeps a missing declaration distinct from the strategy the
// operator accepted. A defaulted status cannot prove the requested value.
func StrategyFields(requested, accepted shared.Text) []ui.Field {
	value := func(v shared.Text) string {
		if v.State == shared.ValueReported && v.Value != nil {
			return *v.Value
		}
		if v.State == shared.ValueInvalid {
			return ui.Paint(ui.Unknown, "unrecognized")
		}
		return ui.Paint(ui.Unknown, "not reported")
	}
	return []ui.Field{
		{Label: "Requested strategy", Value: value(requested)},
		{Label: "Accepted strategy", Value: value(accepted)},
	}
}
