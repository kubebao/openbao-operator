// Package status renders operator-reported cluster status for people.
package status

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// TextOptions select optional sections of the text report.
type TextOptions struct {
	Verbose    bool
	Incomplete bool
	// ValidationPath names a field that could not be interpreted.
	ValidationPath string
	Width          int
}

// WriteText writes a human-readable status report. Use a terminal.Output to adapt styling to the destination.
func WriteText(writer io.Writer, report evidence.Snapshot, options TextOptions) error {
	if options.Width <= 0 {
		options.Width = 100
	}
	var b strings.Builder
	b.WriteString(render.TargetHeading("OpenBaoCluster", report.Target) + "\n")
	if o := report.Observation; o != nil {
		if options.ValidationPath != "" {
			writeRejected(&b, options.ValidationPath)
		} else {
			writeVerdict(&b, report, options)
		}
		writeObservation(&b, report, options)
	} else {
		writeUnavailable(&b, report, options)
	}
	writeCollection(&b, report.Collection, options)
	if report.Observation != nil {
		writeFooter(&b, report, options.Verbose)
	}
	if _, err := io.WriteString(writer, b.String()); err != nil {
		return fmt.Errorf("write status: %w", err)
	}
	return nil
}

func writeUnavailable(b *strings.Builder, report evidence.Snapshot, options TextOptions) {
	b.WriteString("\n" + ui.Status(ui.Bad, "Status unavailable") + "\n")
	b.WriteString("  The cluster " + render.TargetResult(report.ResultCode) + ".\n")
	if options.ValidationPath != "" {
		b.WriteString("  Field: " + options.ValidationPath + "\n")
	}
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
	b.WriteString(ui.Faint("  Rule checks were skipped. The values below are display projections only.") + "\n")
}

// writeVerdict summarizes selected rule results. It never claims health the operator did not report.
func writeVerdict(b *strings.Builder, report evidence.Snapshot, options TextOptions) {
	target := report.Target
	issues, notes, gaps := splitAttention(report.Observation.Attention)
	tone, label := ui.Good, "No issues reported by the operator"
	switch {
	case len(issues) > 0:
		tone, label = ui.Warn, "Needs attention"
	case len(gaps) > 0 || options.Incomplete:
		tone, label = ui.Unknown, "Status incomplete · some checks lack evidence"
	}
	b.WriteString("\n" + ui.Status(tone, label) + "\n")
	for _, item := range append(issues, notes...) {
		b.WriteString(ui.Item(attentionTone(item), item.Summary, options.Width, "  ") + "\n")
		if options.Verbose && item.Field != "" {
			b.WriteString(ui.Faint("    field: "+item.Field) + "\n")
		}
	}
	for _, item := range gaps {
		rule := strings.TrimSuffix(item.Code, "_incomplete")
		why := "not enough evidence to evaluate"
		if conditionGaps := doctor.ConditionGaps(report); rule == "KBAO-CONDITION-001" && len(conditionGaps) > 0 {
			why = strings.Join(conditionGaps, "; ")
		}
		b.WriteString(ui.Item(ui.Unknown, doctor.RuleTitle(rule)+": "+why+"  "+ui.Faint(rule), options.Width, "  ") + "\n")
	}
	if len(issues) > 0 || len(gaps) > 0 {
		b.WriteString(
			ui.NextCommand("Check StatefulSets, Pods, and restores:", render.ClusterCommand(target, "doctor", target.Name), "  "),
		)
	} else {
		b.WriteString(ui.NextCommand("Verify availability for the applied generation",
			render.ClusterCommand(target, "check", target.Name, "--require", "available"), "  "))
	}
}

func writeObservation(b *strings.Builder, report evidence.Snapshot, options TextOptions) {
	o, verbose := report.Observation.Cluster, options.Verbose
	reference := report.CompletedAt
	cluster := []ui.Field{
		{Label: "Version", Value: version(o)},
		{Label: "Voters", Value: replicas(o.DesiredReplicas, o.ReadyReplicas)},
	}
	if verbose || o.ReadReplicas.Desired.Value != nil {
		cluster = append(cluster, ui.Field{Label: "Read replicas", Value: replicas(o.ReadReplicas.Desired, o.ReadReplicas.Ready)})
	}
	cluster = append(cluster, ui.Field{Label: "Available", Value: availability(o)})
	if verbose || o.Phase.Value != nil {
		cluster = append(cluster, ui.Field{Label: "Phase", Value: known(o.Phase)})
	}
	cluster = append(cluster, ui.Field{Label: "Generation", Value: generation(o)})
	// Rejected evidence keeps no capture, so its strategies stay hidden.
	if report.Cluster() != nil && (verbose || o.UpgradeStrategy.Value != nil || o.AcceptedUpgradeStrategy.Value != nil) {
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
	if upgrade := o.Upgrade; upgrade.State == shared.ObjectReported {
		value := known(upgrade.FromVersion) + " → " + known(upgrade.TargetVersion) +
			" · partition " + number(upgrade.CurrentPartition.Value)
		if upgrade.StartedAt.Value != nil {
			value += ui.Faint(" · started " + render.Timestamp(upgrade.StartedAt, reference))
		}
		if upgrade.Failure.State == shared.ObjectReported {
			value += "\n" + ui.Paint(ui.Bad, "failed: "+known(upgrade.Failure.Reason))
		}
		fields = append(fields, ui.Field{Label: "Rolling upgrade", Value: value})
	}
	if blueGreen := o.BlueGreen; blueGreen.State == shared.ObjectReported {
		fields = append(
			fields,
			ui.Field{Label: "Blue/green upgrade", Value: known(blueGreen.Phase) + " · target " + known(blueGreen.GreenVersion)},
		)
	}
	if restore := o.LegacyRestore; restore.State == shared.ObjectReported {
		fields = append(fields, ui.Field{Label: "Restore restart", Value: known(restore.Name) + " · completed " +
			render.Timestamp(restore.RestartCompletedAt, reference)})
	}
	return fields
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

func writeFooter(b *strings.Builder, report evidence.Snapshot, verbose bool) {
	reference := report.Observation.Cluster.Reference
	b.WriteString("\n" + ui.Faint(fmt.Sprintf(
		"Collected %s via %s · operator release not qualified; known v1alpha1 fields only",
		reference.CollectedAt.Value.Format(time.RFC3339), report.Target.APIVersion)) + "\n")
	if verbose {
		identity := []string{}
		if report.Target.KubernetesCluster != "" {
			identity = append(identity, "Kubernetes cluster "+report.Target.KubernetesCluster)
		}
		if report.Target.UID != "" {
			identity = append(identity, "UID "+report.Target.UID)
		}
		if version := reference.ResourceVersion.Reported(); version != "" {
			identity = append(identity, "resource version "+version)
		}
		if len(identity) > 0 {
			b.WriteString(ui.Faint(strings.Join(identity, " · ")) + "\n")
		}
	}
	b.WriteString(
		ui.Faint("Values are what the operator reports; kubebao does not probe OpenBao. Use -v for interpretation limits.") + "\n",
	)
}

func section(b *strings.Builder, title string, fields []ui.Field, labelWidth int) {
	if len(fields) == 0 {
		return
	}
	b.WriteString("\n" + ui.Heading(title) + "\n" + ui.AlignedFields(fields, "  ", labelWidth))
}

func version(o *shared.Cluster) string {
	observed, desired := o.ObservedVersion.Reported(), o.DesiredVersion.Reported()
	switch {
	case observed == "" && desired == "":
		return ui.Paint(ui.Unknown, "not reported")
	case observed == "":
		return desired + ui.Faint(" desired · running version not reported")
	case desired == "" || observed == desired:
		return observed
	default:
		return observed + " running · " + ui.Paint(ui.Info, desired+" desired")
	}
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

func availability(o *shared.Cluster) string {
	c := o.Conditions.Find("Available")
	if c == nil {
		return ui.Paint(ui.Unknown, "not reported")
	}
	value := conditionStatus(c.Status)
	if reason := c.Reason.Reported(); reason != "" {
		value += " · " + reason
	}
	switch c.Acknowledgement(o.Generation) {
	case shared.GenerationUnknown:
		value += ui.Faint(" · generation acknowledgement unknown")
	case shared.GenerationStale, shared.GenerationInconsistent:
		value += ui.Paint(ui.Warn, " · stale (generation "+number(c.ObservedGeneration.Value)+")")
	case shared.GenerationCurrent:
	}
	return value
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

// splitAttention separates findings that need action from informational notes and from incomplete evaluations.
func splitAttention(items []evidence.Attention) ([]evidence.Attention, []evidence.Attention, []evidence.Attention) {
	issues, notes, gaps := []evidence.Attention{}, []evidence.Attention{}, []evidence.Attention{}
	for _, item := range items {
		switch {
		case strings.HasSuffix(item.Code, "_incomplete"):
			gaps = append(gaps, item)
		case item.Severity == "info":
			notes = append(notes, item)
		default:
			issues = append(issues, item)
		}
	}
	return issues, notes, gaps
}

func attentionTone(item evidence.Attention) ui.Tone {
	switch item.Severity {
	case "info":
		return ui.Info
	case "error":
		return ui.Bad
	default:
		return ui.Warn
	}
}
