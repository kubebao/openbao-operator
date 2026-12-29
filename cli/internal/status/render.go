// Package status renders operator-reported cluster status for people.
package status

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// View contains the same observation as a row in cluster list.
type View struct {
	evidence.Read
	Observation *evidence.Observation `json:"observation,omitempty"`
}

// TextOptions select optional sections of the text report.
type TextOptions struct {
	Verbose    bool
	Incomplete bool
	// ValidationPath names a field that could not be interpreted.
	ValidationPath string
	Width          int
}

// WriteText writes a human-readable status report. Use a terminal.Output to adapt styling to the destination.
func WriteText(writer io.Writer, report View, options TextOptions) error {
	if options.Width <= 0 {
		options.Width = 100
	}
	var b strings.Builder
	b.WriteString(render.TargetHeading("OpenBaoCluster", report.Target) + "\n")
	switch {
	case options.ValidationPath != "":
		writeRejected(&b, options.ValidationPath)
	case report.Observation == nil:
		writeUnavailable(&b, report)
	default:
		writeVerdict(&b, report, options)
		writeObservation(&b, report, options)
		if options.Verbose {
			writeFooter(&b, report)
		}
	}
	writeCollection(&b, report.Collection, options)
	if _, err := io.WriteString(writer, b.String()); err != nil {
		return fmt.Errorf("write status: %w", err)
	}
	return nil
}

func writeUnavailable(b *strings.Builder, report View) {
	b.WriteString("\n" + ui.Status(ui.Bad, "Status unavailable") + "\n")
	b.WriteString("  The cluster " + render.TargetResult(report.ResultCode) + ".\n")
	if report.ResultCode == "not_found" {
		b.WriteString(
			ui.NextCommand("Check the namespace and context, or list clusters:", render.ClusterCommand(report.Target, "list"), "  "),
		)
	}
}

// writeRejected replaces the verdict when normalized evidence failed validation: no rule ran.
func writeRejected(b *strings.Builder, path string) {
	b.WriteString("\n" + ui.Status(ui.Bad, "Reported fields cannot be interpreted") + "\n")
	b.WriteString("  Field: " + path + "\n")
}

// writeVerdict summarizes selected rule results. It never claims health the operator did not report.
func writeVerdict(b *strings.Builder, report View, options TextOptions) {
	o := report.Observation
	tone, label := ui.Unknown, "Availability unconfirmed"
	switch {
	case o.Acknowledgement == shared.GenerationStale:
		label = "The operator has observed generation " + number(o.ObservedGeneration) + " of " + number(o.Generation) + "."
	case issues(o) > 0 || o.Available == shared.ConditionFalse:
		tone, label = ui.Warn, "Needs attention"
	case o.Available == shared.ConditionTrue:
		tone, label = ui.Good, "Available for the observed generation"
	}
	b.WriteString("\n" + ui.Status(tone, label) + "\n")
	for _, item := range o.Attention {
		summary := item.Summary
		if options.Verbose {
			summary += "  " + ui.Faint(string(item.Rule))
		}
		b.WriteString(ui.Item(attentionTone(item), summary, options.Width, "  ") + "\n")
	}
	if len(o.Missing) > 0 {
		names := make([]string, 0, len(o.Missing))
		for _, id := range o.Missing {
			name := render.RuleTitle(string(id))
			if id == diagnose.RuleCondition {
				if gaps := render.ConditionGaps(o.Cluster); len(gaps) > 0 {
					name += " (" + strings.Join(gaps, ", ") + ")"
				}
			}
			names = append(names, name)
		}
		b.WriteString(ui.Item(ui.Unknown, "Unconfirmed checks · "+strings.Join(names, ", "), options.Width, "  ") + "\n")
	}
	if issues(o) > 0 || len(o.Missing) > 0 {
		b.WriteString(
			ui.NextCommand(
				"Check StatefulSets, Pods and restores",
				render.ClusterCommand(report.Target, "doctor", report.Target.Name),
				"  ",
			),
		)
	}
}

func issues(o *evidence.Observation) int {
	n := 0
	for _, item := range o.Attention {
		if item.Severity != diagnose.SeverityInfo {
			n++
		}
	}
	return n
}

func attentionTone(item evidence.Attention) ui.Tone {
	switch item.Severity {
	case diagnose.SeverityInfo:
		return ui.Info
	case diagnose.SeverityError, diagnose.SeverityCritical:
		return ui.Bad
	case diagnose.SeverityWarning:
		return ui.Warn
	}
	return ui.Unknown
}

func writeObservation(b *strings.Builder, report View, options TextOptions) {
	o, verbose := report.Observation.Cluster, options.Verbose
	reference := report.CompletedAt
	cluster := []ui.Field{
		{Label: "Version", Value: version(o)},
		{Label: "Voters", Value: replicas(o.DesiredReplicas, o.ReadyReplicas)},
	}
	if verbose || o.ReadReplicas.Desired.Value != nil {
		cluster = append(cluster, ui.Field{Label: "Read replicas", Value: replicas(o.ReadReplicas.Desired, o.ReadReplicas.Ready)})
	}
	cluster = append(
		cluster,
		ui.Field{Label: "Available", Value: conditionStatus(report.Observation.Available)},
		ui.Field{Label: "Voter template", Value: template(report.Observation.VoterTemplateCurrent)},
	)
	cluster = append(cluster, voterFields(report.Observation, verbose)...)
	if verbose || o.Phase.Value != nil {
		cluster = append(cluster, ui.Field{Label: "Phase", Value: known(o.Phase)})
	}
	cluster = append(cluster, ui.Field{Label: "Generation", Value: generation(o)})
	if verbose || o.UpgradeStrategy.Reported() != o.AcceptedUpgradeStrategy.Reported() {
		cluster = append(cluster, render.StrategyFields(o.UpgradeStrategy, o.AcceptedUpgradeStrategy)...)
	}
	cluster = append(cluster, controllerErrors(o, verbose)...)
	controls := controlFields(o, reference, verbose)
	ops := operations(o, reference, verbose)
	width := ui.LabelWidth(cluster, controls, ops)
	section(b, "Cluster", cluster, width)
	section(b, "Controls", controls, width)
	section(b, "Operations", ops, width)

	if verbose {
		writeConditions(b, o)
		b.WriteString("\n" + ui.Heading("Interpretation limits") + "\n")
		for _, limitation := range evidence.Limitations() {
			b.WriteString(ui.Item(ui.Neutral, limitation, options.Width, "  ") + "\n")
		}
	}
}

func voterFields(report *evidence.Observation, verbose bool) []ui.Field {
	o := report.Cluster
	var fields []ui.Field
	if v := o.Voters; v != nil {
		if verbose || v.Version.Reported() != o.ObservedVersion.Reported() {
			fields = append(fields, ui.Field{Label: "Voter version", Value: known(v.Version)})
		}
		if verbose || report.VoterTemplateCurrent != shared.ConditionTrue {
			fields = append(fields, ui.Field{Label: "Updated voters", Value: number(v.UpdatedReplicas.Value)})
		}
		if verbose || v.SealedReplicas.Value == nil || *v.SealedReplicas.Value != 0 {
			fields = append(fields, ui.Field{Label: "Sealed voters", Value: number(v.SealedReplicas.Value)})
		}
		if verbose {
			fields = append(fields, ui.Field{Label: "Reported leader", Value: known(v.ReportedLeader)})
		}
	}

	return fields
}

func controlFields(o *shared.Cluster, reference time.Time, verbose bool) []ui.Field {
	controls := []ui.Field{
		{Label: "Reconciliation", Value: reconciliation(o.Paused.Value)},
		{Label: "Maintenance", Value: maintenance(o.Maintenance.Enabled.Value)},
	}
	if verbose || o.RestoreHold.Value != nil {
		controls = append(controls, ui.Field{Label: "Restore hold", Value: hold(o.RestoreHold.Reported())})
	}
	if lock := o.OperationLock; lock.State == shared.ObjectReported {
		controls = append(controls, ui.Field{Label: "Operation lock", Value: ui.Paint(ui.Warn, known(lock.Operation)) +
			" held by " + known(lock.Holder) + ui.Faint(" · renewed "+render.Timestamp(lock.RenewedAt, reference))})
	} else if verbose {
		controls = append(controls, ui.Field{Label: "Operation lock", Value: "not reported"})
	}
	if glass := o.BreakGlass; glass.State == shared.ObjectReported {
		controls = append(controls, ui.Field{Label: "Break glass", Value: breakGlass(glass)})
	} else if verbose {
		controls = append(controls, ui.Field{Label: "Break glass", Value: "not reported"})
	}
	return controls
}

func operations(o *shared.Cluster, reference time.Time, verbose bool) []ui.Field {
	fields := []ui.Field{}
	if backup := o.Backup; backup.State == shared.ObjectReported {
		fields = append(fields, render.RestoreTestFields(evidence.SummarizeRestoreTest(backup))...)
		fields = append(fields, ui.Field{Label: "Last backup", Value: render.Timestamp(backup.LastSuccessAt, reference)})
		if failures := backup.ConsecutiveFailures.Value; failures != nil && *failures > 0 {
			failure := ui.Paint(ui.Bad, number(failures)+" consecutive failures")
			if reason := backup.LastFailureReason.Reported(); reason != "" {
				failure += " · " + reason
			}
			fields = append(fields, ui.Field{Label: "Backup failures", Value: failure})
		} else if verbose {
			fields = append(fields, ui.Field{Label: "Backup failures", Value: number(failures)})
		}
		if verbose || backup.NextScheduledAt.Value != nil {
			fields = append(fields, ui.Field{Label: "Next backup", Value: render.Timestamp(backup.NextScheduledAt, time.Time{})})
		}
		if verbose {
			fields = append(fields, ui.Field{Label: "Last attempt", Value: render.Timestamp(backup.LastAttemptAt, reference)})
		}
	} else {
		fields = append(fields, ui.Field{Label: "Backups", Value: "not reported"})
	}
	fields = append(fields, upgradeFields(o, verbose)...)
	if restore := o.LegacyRestore; restore.State == shared.ObjectReported {
		fields = append(fields, ui.Field{Label: "Restore restart", Value: known(restore.Name) + " · completed " +
			render.Timestamp(restore.RestartCompletedAt, reference)})
	}
	return fields
}

func upgradeFields(o *shared.Cluster, verbose bool) []ui.Field {
	fields := []ui.Field{}
	if o.ActiveUpgrade != nil {
		fields = append(fields, ui.Field{Label: "Active upgrade", Value: attempt(o.ActiveUpgrade, o.ActiveUpgrade.Stage, verbose)})
	}
	if o.LastUpgrade != nil {
		fields = append(fields, ui.Field{Label: "Last upgrade", Value: attempt(o.LastUpgrade, o.LastUpgrade.Outcome, verbose)})
	}
	if len(fields) != 0 {
		return fields
	}
	if u := o.Upgrade; u.State == shared.ObjectReported {
		fields = append(
			fields,
			ui.Field{
				Label: "Rolling checkpoint",
				Value: known(u.FromVersion) + " → " + known(u.TargetVersion) + " · partition " + number(u.CurrentPartition.Value),
			},
		)
	}
	if bg := o.BlueGreen; bg.State == shared.ObjectReported && bg.Phase.Reported() != "Idle" {
		fields = append(fields, ui.Field{Label: "Blue/green checkpoint", Value: known(bg.Phase) + " · target " + known(bg.GreenVersion)})
	}
	return fields
}

func attempt(u *shared.UpgradeRecord, state string, verbose bool) string {
	if u.State != shared.ObjectReported {
		return ui.Paint(ui.Unknown, "invalid report")
	}
	result := u.FromVersion + " → " + u.TargetVersion + " · " + state
	if verbose {
		result += " · " + u.Strategy + " · " + u.ExecutionID
	}
	return result
}

func controllerErrors(o *shared.Cluster, verbose bool) []ui.Field {
	fields := []ui.Field{}
	for _, item := range []struct {
		label string
		value shared.ControllerError
	}{{"Workload errors", o.WorkloadError}, {"Admin op errors", o.AdminOpsError}} {
		switch {
		case item.value.State == shared.ObjectReported:
			value := ui.Paint(ui.Bad, known(item.value.Reason))
			if at := evidence.FormatTime(item.value.At); at != "" {
				value += ui.Faint(" · " + at)
			}
			fields = append(fields, ui.Field{Label: item.label, Value: value})
		case verbose:
			fields = append(fields, ui.Field{Label: item.label, Value: "none reported"})
		}
	}
	return fields
}

func writeConditions(b *strings.Builder, o *shared.Cluster) {
	rows := [][]string{}
	for _, c := range o.Conditions.Values {
		current := "unknown"
		switch c.Acknowledgement(o.Generation) {
		case shared.GenerationCurrent:
			current = "current"
		case shared.GenerationStale, shared.GenerationInconsistent:
			current = "stale"
		}
		rows = append(rows, []string{
			c.Type, conditionStatus(c.Status), known(c.Reason),
			number(c.ObservedGeneration.Value) + " (" + current + ")", render.Timestamp(c.LastTransitionAt, time.Time{}),
		})
	}
	if len(rows) > 0 {
		b.WriteString("\n" + ui.Heading("Conditions") + "\n")
		b.WriteString(ui.Table([]string{"TYPE", "STATUS", "REASON", "GENERATION", "LAST TRANSITION"}, rows, "  "))
	}
}

func writeCollection(b *strings.Builder, steps []evidence.Step, options TextOptions) {
	table := render.CollectionTable(steps, options.Verbose, "  ")
	if table != "" {
		title := "Collection problems"
		if options.Verbose {
			title = "Collection"
		}
		b.WriteString("\n" + ui.Heading(title) + "\n" + table)
	}
	if options.Incomplete {
		b.WriteString(ui.Status(ui.Unknown, "Collection is incomplete; values that could not be read are shown as unknown.") + "\n")
	}
}

func writeFooter(b *strings.Builder, report View) {
	ref := report.Observation.Cluster.Reference
	b.WriteString(
		"\n" + ui.Faint(
			"Collected "+evidence.FormatTime(
				ref.CollectedAt,
			)+" · "+report.Target.APIVersion+" · UID "+report.Target.UID+" · resource version "+known(
				ref.ResourceVersion,
			),
		) + "\n",
	)
}

func section(b *strings.Builder, title string, fields []ui.Field, labelWidth int) {
	if len(fields) == 0 {
		return
	}
	b.WriteString("\n" + ui.Heading(title) + "\n" + ui.AlignedFields(fields, "  ", labelWidth))
}

func version(o *shared.Cluster) string {
	return "installed " + known(o.ObservedVersion) + " · requested " + known(o.DesiredVersion)
}

func template(status shared.ConditionStatus) string {
	switch status {
	case shared.ConditionTrue:
		return ui.Paint(ui.Good, "current")
	case shared.ConditionFalse:
		return ui.Paint(ui.Warn, "pending")
	case shared.ConditionUnknown:
		return ui.Paint(ui.Unknown, "unconfirmed")
	}
	return ui.Paint(ui.Unknown, "unconfirmed")
}

func replicas(want, have shared.Integer) string {
	desired, ready := want.Value, have.Value
	switch {
	case ready == nil && desired == nil:
		return ui.Paint(ui.Unknown, "not reported")
	case ready == nil:
		return ui.Paint(ui.Unknown, "unknown") + " of " + number(desired) + " ready"
	case desired == nil:
		return number(ready) + " ready" + ui.Faint(" · desired count not reported")
	case *ready == *desired:
		return ui.Paint(ui.Good, number(ready)+" of "+number(desired)+" ready")
	default:
		return ui.Paint(ui.Warn, number(ready)+" of "+number(desired)+" ready")
	}
}

func conditionStatus(status shared.ConditionStatus) string {
	switch status {
	case shared.ConditionTrue:
		return ui.Paint(ui.Good, "True")
	case shared.ConditionFalse:
		return ui.Paint(ui.Bad, "False")
	default:
		return ui.Paint(ui.Unknown, string(status))
	}
}

func generation(o *shared.Cluster) string {
	switch o.Acknowledgement() {
	case shared.GenerationUnknown:
		return number(o.Generation.Value) + ui.Faint(" · operator acknowledgement unknown")
	case shared.GenerationCurrent:
		return number(o.Generation.Value) + ui.Faint(" · observed by the operator")
	default:
		return ui.Paint(ui.Warn, number(o.Generation.Value)+" · operator has observed "+number(o.ObservedGeneration.Value))
	}
}

func reconciliation(paused *bool) string {
	switch {
	case paused == nil:
		return ui.Paint(ui.Unknown, "unknown")
	case *paused:
		return ui.Paint(ui.Warn, "paused")
	default:
		return "active"
	}
}

func maintenance(enabled *bool) string {
	switch {
	case enabled == nil:
		return ui.Faint("not reported")
	case *enabled:
		return ui.Paint(ui.Warn, "enabled") + ui.Faint(" · requested; propagation to workloads not checked")
	default:
		return "disabled"
	}
}

func hold(value string) string {
	if value == "" {
		return "not reported"
	}
	return ui.Paint(ui.Warn, value)
}

func breakGlass(glass shared.BreakGlass) string {
	switch active := glass.Active.Value; {
	case active == nil:
		return ui.Paint(ui.Unknown, "state unknown")
	case *active:
		value := ui.Paint(ui.Bad, "active")
		if reason := glass.Reason.Reported(); reason != "" {
			value += " · " + reason
		}
		return value
	default:
		return "inactive"
	}
}

func known(value shared.Text) string {
	if reported := value.Reported(); reported != "" {
		return reported
	}
	return "not reported"
}

func number(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return strconv.FormatInt(*value, 10)
}
