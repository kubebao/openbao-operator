package status

import (
	"fmt"
	"io"
	"strings"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// ListView is the input of the cluster list text view.
type ListView struct {
	CompletedAt   time.Time
	Verbose       bool
	Target        evidence.Target
	AllNamespaces bool
	ResultCode    string
	Rows          []evidence.ListedCluster
	Collection    []evidence.Step
	Width         int
}

// WriteList writes a human-readable table of clusters. Use a terminal.Output to adapt styling to the destination.
func WriteList(writer io.Writer, view ListView) error {
	var b strings.Builder
	scope := "namespace " + view.Target.Namespace
	if view.AllNamespaces {
		scope = "all namespaces"
	}
	context := []string{scope}
	if view.Target.Context != "" {
		context = append(context, "context "+view.Target.Context)
	}
	if view.Target.APIGroup != "" {
		context = append(context, view.Target.APIGroup)
	}
	b.WriteString(ui.Bold("OpenBaoClusters") + "  " + ui.Faint(strings.Join(context, " · ")) + "\n")
	switch view.ResultCode {
	case "completed", "incomplete":
		writeRows(&b, view)
	case "not_found":
		if view.Target.APIGroup != "" {
			b.WriteString(
				"\n" + ui.Status(ui.Bad, "The selected API group "+view.Target.APIGroup+" does not serve OpenBaoCluster") + "\n",
			)
			b.WriteString("  Check --api-group, the context and the operator installation.\n")
			break
		}
		b.WriteString("\n" + ui.Status(ui.Bad, "The OpenBaoCluster API is not served by this Kubernetes cluster") + "\n")
		b.WriteString("  Neither kubebao.org nor openbao.org serves OpenBaoCluster. Check the context and the operator installation.\n")
	case "ambiguous_api_group":
		b.WriteString("\n" + ui.Status(ui.Bad, "Both kubebao.org and openbao.org serve OpenBaoCluster") + "\n")
		b.WriteString("  Choose one with --api-group.\n")
	default:
		b.WriteString("\n" + ui.Status(ui.Bad, "Clusters could not be listed") + "\n")
		b.WriteString("  The list " + ui.Humanize(view.ResultCode) + ".\n")
	}
	if table := render.CollectionTable(view.Collection, view.Verbose, "  "); table != "" {
		title := "Collection problems"
		if view.Verbose {
			title = "Collection"
		}
		b.WriteString("\n" + ui.Heading(title) + "\n" + table)
	}
	if view.ResultCode == "incomplete" {
		b.WriteString(ui.Status(ui.Unknown, "Incomplete list · unreadable clusters are omitted.") + "\n")
		b.WriteString(render.ListAccessHint(view.Collection, view.AllNamespaces))
	}
	if _, err := io.WriteString(writer, b.String()); err != nil {
		return fmt.Errorf("write cluster list: %w", err)
	}
	return nil
}

func writeRows(b *strings.Builder, view ListView) {
	if len(view.Rows) == 0 {
		if view.ResultCode != "completed" {
			return
		}
		b.WriteString("\n  No OpenBaoClusters found.\n")
		if !view.AllNamespaces {
			target := view.Target
			target.Namespace = ""
			b.WriteString(ui.NextCommand("Search every namespace:", render.ClusterCommand(target, "list", "-A"), "  "))
		}
		return
	}
	headers := []string{"NAME", "OPENBAO", "VOTERS", "AVAILABLE", "TEMPLATE", "CONTROLS", "ATTENTION", "LAST BACKUP"}
	if view.Verbose {
		headers = append(headers, "UID")
	}
	if view.AllNamespaces {
		headers = append([]string{"NAMESPACE"}, headers...)
	}
	rows := make([][]string, 0, len(view.Rows))
	for _, r := range view.Rows {
		row := listRow(r, view.CompletedAt)
		if view.Verbose {
			row = append(row, r.UID)
		}
		if view.AllNamespaces {
			row = append([]string{r.Namespace}, row...)
		}
		rows = append(rows, row)
	}
	b.WriteString("\n" + ui.Inventory(headers, rows, "  ", view.Width))
	b.WriteString(ui.Faint("  OpenBao shows the installed version. An arrow points to the requested version.") + "\n")
	first := view.Rows[0]
	for _, row := range view.Rows {
		if o := row.Observation; o == nil || issues(o) > 0 || len(o.Missing) > 0 {
			first = row
			break
		}
	}
	target := view.Target
	target.Namespace = first.Namespace
	example := render.ClusterCommand(target, "status", first.Name)
	b.WriteString("\n" + ui.NextCommand("Show one cluster in detail:", example, "  "))
}

func controlsSummary(o *shared.Cluster) string {
	paused, maintenance := o.Paused.Value, o.Maintenance.Enabled.Value
	var active []string
	if paused != nil && *paused {
		active = append(active, "paused")
	}
	if maintenance != nil && *maintenance {
		active = append(active, "maintenance")
	}
	if paused == nil || maintenance == nil {
		active = append(active, "?")
	}
	if len(active) == 0 {
		return "none"
	}
	return strings.Join(active, ", ")
}

func listRow(r evidence.ListedCluster, at time.Time) []string {
	s := r.Observation
	if s == nil {
		return []string{r.Name, "?", "?", "?", "?", "?", "✗ cannot interpret", "?"}
	}
	o := s.Cluster
	age := render.Since(o.Backup.LastSuccessAt, at)
	if age == "" {
		age = "unknown"
	}
	return []string{
		r.Name,
		shortVersion(o),
		shortReplicas(o.DesiredReplicas.Value, o.ReadyReplicas.Value),
		conditionStatus(s.Available),
		template(s.VoterTemplateCurrent),
		controlsSummary(o),
		attention(s),
		age,
	}
}

func shortVersion(o *shared.Cluster) string {
	observed, desired := o.ObservedVersion.Reported(), o.DesiredVersion.Reported()
	switch {
	case observed == "" && desired == "":
		return ui.Faint("unknown")
	case observed == "":
		return ui.Faint("unknown") + " → " + ui.Paint(ui.Info, desired)
	case desired == "" || desired == observed:
		return observed
	default:
		return observed + " → " + ui.Paint(ui.Info, desired)
	}
}

func shortReplicas(desired, ready *int64) string {
	if ready == nil || desired == nil {
		return ui.Faint("unknown")
	}
	tone := ui.Good
	if *ready != *desired {
		tone = ui.Warn
	}
	return ui.Paint(tone, fmt.Sprintf("%d/%d", *ready, *desired))
}

func attention(o *evidence.Observation) string {
	switch n := issues(o); {
	case n == 1:
		return ui.Paint(ui.Warn, "! 1 issue")
	case n > 1:
		return ui.Paint(ui.Warn, fmt.Sprintf("! %d issues", n))
	case len(o.Missing) > 0:
		return ui.Paint(ui.Unknown, "? incomplete")
	default:
		return "—"
	}
}
