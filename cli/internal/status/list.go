package status

import (
	"fmt"
	"io"
	"strings"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
)

// ListRow is one listed cluster. Rejected marks normalized evidence that failed validation.
type ListRow struct {
	UID         string
	Namespace   string
	Name        string
	Observation *evidence.Observation
	Rejected    bool
}

// ListView is the input of the cluster list text view.
type ListView struct {
	CompletedAt   time.Time
	Verbose       bool
	Target        evidence.Target
	AllNamespaces bool
	ResultCode    string
	Rows          []ListRow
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
	headers := []string{"NAME", "VERSION", "VOTERS", "AVAILABLE", "RECONCILIATION", "MAINTENANCE", "ATTENTION", "LAST BACKUP"}
	compact := view.Width > 0 && view.Width < 96
	if compact {
		headers = []string{"NAME", "VERSION", "VOTERS", "AVAILABLE", "CONTROLS", "ATTENTION", "LAST BACKUP"}
	}
	if view.Verbose {
		headers = append(headers, "UID")
	}
	if view.AllNamespaces {
		headers = append([]string{"NAMESPACE"}, headers...)
	}
	rows := make([][]string, 0, len(view.Rows))
	for _, r := range view.Rows {
		row := listRow(r)
		if compact {
			row = append(row[:4], controlsSummary(r.Observation), row[6])
		}
		age := ""
		if r.Observation != nil && r.Observation.Backup != nil {
			age = render.Since(r.Observation.Backup.LastBackupTime, view.CompletedAt)
		}
		if age == "" {
			age = "unknown"
		}
		row = append(row, age)
		if view.Verbose {
			row = append(row, r.UID)
		}
		if view.AllNamespaces {
			row = append([]string{r.Namespace}, row...)
		}
		rows = append(rows, row)
	}
	b.WriteString("\n" + ui.Inventory(headers, rows, "  ", view.Width))
	first := view.Rows[0]
	for _, row := range view.Rows {
		if row.Observation == nil || row.Rejected {
			first = row
			break
		}
		issues, _, gaps := splitAttention(row.Observation.Attention)
		if len(issues)+len(gaps) > 0 {
			first = row
			break
		}
	}
	target := view.Target
	target.Namespace = first.Namespace
	example := render.ClusterCommand(target, "status", first.Name)
	b.WriteString("\n" + ui.NextCommand("Show one cluster in detail:", example, "  "))
}

func controlsSummary(o *evidence.Observation) string {
	if o == nil {
		return "unknown"
	}
	var active []string
	if o.Paused != nil && *o.Paused {
		active = append(active, "paused")
	}
	if o.MaintenanceEnabled != nil && *o.MaintenanceEnabled {
		active = append(active, "maintenance")
	}
	if o.Paused == nil || o.MaintenanceEnabled == nil {
		active = append(active, "?")
	}
	if len(active) == 0 {
		return "none"
	}
	return strings.Join(active, ", ")
}

func listRow(r ListRow) []string {
	o := r.Observation
	if o == nil {
		return []string{r.Name, "", "", "", "", "", ui.Paint(ui.Unknown, "? not observed")}
	}
	available := ui.Paint(ui.Unknown, "unknown")
	if o.Available != nil {
		available = conditionStatus(o.Available.Status)
	}
	maintenanceValue := ui.Faint("unknown")
	if o.MaintenanceEnabled != nil {
		maintenanceValue = "disabled"
		if *o.MaintenanceEnabled {
			maintenanceValue = ui.Paint(ui.Warn, "enabled")
		}
	}
	return []string{r.Name, shortVersion(o), shortReplicas(o.Voters), available, reconciliation(o.Paused), maintenanceValue, attention(r)}
}

func shortVersion(o *evidence.Observation) string {
	switch {
	case o.ObservedVersion == "" && o.DesiredVersion == "":
		return ui.Faint("unknown")
	case o.ObservedVersion == "":
		return o.DesiredVersion + ui.Faint(" (desired)")
	case o.DesiredVersion == "" || o.DesiredVersion == o.ObservedVersion:
		return o.ObservedVersion
	default:
		return o.ObservedVersion + " → " + ui.Paint(ui.Info, o.DesiredVersion)
	}
}

func shortReplicas(r evidence.Replicas) string {
	if r.Ready == nil || r.Desired == nil {
		return ui.Faint("unknown")
	}
	tone := ui.Good
	if *r.Ready != *r.Desired {
		tone = ui.Warn
	}
	return ui.Paint(tone, fmt.Sprintf("%d/%d", *r.Ready, *r.Desired))
}

func attention(r ListRow) string {
	if r.Rejected {
		return ui.Paint(ui.Bad, "✗ cannot interpret")
	}
	issueItems, _, gapItems := splitAttention(r.Observation.Attention)
	issues, gaps := len(issueItems), len(gapItems)
	switch {
	case issues == 1:
		return ui.Paint(ui.Warn, "! 1 issue")
	case issues > 1:
		return ui.Paint(ui.Warn, fmt.Sprintf("! %d issues", issues))
	case gaps > 0:
		return ui.Paint(ui.Unknown, "? evidence incomplete")
	default:
		return "—"
	}
}
