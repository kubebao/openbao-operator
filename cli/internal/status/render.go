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
	target, o := report.Target, report.Observation
	issues, notes, gaps := splitAttention(o.Attention)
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
	o, verbose := report.Observation, options.Verbose
	reference := report.CompletedAt
	cluster := []ui.Field{
		{Label: "Version", Value: version(o)},
		{Label: "Voters", Value: replicas(o.Voters)},
	}
	if verbose || o.ReadReplicas.Desired != nil {
		cluster = append(cluster, ui.Field{Label: "Read replicas", Value: replicas(o.ReadReplicas)})
	}
	cluster = append(cluster, ui.Field{Label: "Available", Value: availability(o.Available)})
	if verbose || o.Phase != "" {
		cluster = append(cluster, ui.Field{Label: "Phase", Value: known(o.Phase)})
	}
	cluster = append(cluster, ui.Field{Label: "Generation", Value: generation(o)})
	if capture := report.NormalizedEvidence; capture != nil && len(capture.Clusters) == 1 {
		if current := capture.Clusters[0].Observation; current != nil &&
			(verbose || current.UpgradeStrategy.Value != nil || current.AcceptedUpgradeStrategy.Value != nil) {
			cluster = append(cluster, render.StrategyFields(current.UpgradeStrategy, current.AcceptedUpgradeStrategy)...)
		}
	}
	cluster = append(cluster, controllerErrors(o, verbose)...)
	controls := controlFields(o, reference, verbose)
	ops := operations(o, reference, verbose)
	width := ui.LabelWidth(cluster, controls, ops)
	section(b, "Cluster", cluster, width)
	section(b, "Controls", controls, width)
	section(b, "Operations", ops, width)

	if verbose {
		writeConditions(b, o.Conditions)
	}
	if verbose && len(o.Limitations) > 0 {
		b.WriteString("\n" + ui.Heading("Interpretation limits") + "\n")
		for _, limitation := range o.Limitations {
			b.WriteString(ui.Item(ui.Neutral, limitation, options.Width, "  ") + "\n")
		}
	}
}

func controlFields(o *evidence.Observation, reference time.Time, verbose bool) []ui.Field {
	controls := []ui.Field{
		{Label: "Reconciliation", Value: reconciliation(o.Paused)},
		{Label: "Maintenance", Value: maintenance(o.MaintenanceEnabled)},
	}
	if verbose || o.RestoreHold != "" {
		controls = append(controls, ui.Field{Label: "Restore hold", Value: hold(o.RestoreHold)})
	}
	if lock := o.OperationLock; lock != nil {
		controls = append(controls, ui.Field{Label: "Operation lock", Value: ui.Paint(ui.Warn, known(lock.Operation)) +
			" held by " + known(lock.Holder) + ui.Faint(" · renewed "+render.Timestamp(lock.RenewedAt, reference))})
	} else if verbose {
		controls = append(controls, ui.Field{Label: "Operation lock", Value: "not reported"})
	}
	if glass := o.BreakGlass; glass != nil {
		controls = append(controls, ui.Field{Label: "Break glass", Value: breakGlass(glass)})
	} else if verbose {
		controls = append(controls, ui.Field{Label: "Break glass", Value: "not reported"})
	}
	return controls
}

func operations(o *evidence.Observation, reference time.Time, verbose bool) []ui.Field {
	fields := []ui.Field{}
	if backup := o.Backup; backup != nil {
		fields = append(fields, render.RestoreTestFields(backup.RestoreTest)...)
		fields = append(fields, ui.Field{Label: "Last backup", Value: render.Timestamp(backup.LastBackupTime, reference)})
		if backup.ConsecutiveFailures != nil && *backup.ConsecutiveFailures > 0 {
			failure := ui.Paint(ui.Bad, number(backup.ConsecutiveFailures)+" consecutive failures")
			if backup.LastFailureReason != "" {
				failure += " · " + backup.LastFailureReason
			}
			fields = append(fields, ui.Field{Label: "Backup failures", Value: failure})
		} else if verbose {
			fields = append(fields, ui.Field{Label: "Backup failures", Value: number(backup.ConsecutiveFailures)})
		}
		if verbose || backup.NextScheduledBackup != "" {
			fields = append(fields, ui.Field{Label: "Next backup", Value: known(backup.NextScheduledBackup)})
		}
		if verbose {
			fields = append(fields, ui.Field{Label: "Last attempt", Value: render.Timestamp(backup.LastAttemptTime, reference)})
		}
	} else {
		fields = append(fields, ui.Field{Label: "Backups", Value: "not reported"})
	}
	if upgrade := o.Upgrade; upgrade != nil {
		value := known(upgrade.FromVersion) + " → " + known(upgrade.TargetVersion) + " · partition " + number(upgrade.CurrentPartition)
		if upgrade.StartedAt != "" {
			value += ui.Faint(" · started " + render.Timestamp(upgrade.StartedAt, reference))
		}
		if upgrade.Failure != nil {
			value += "\n" + ui.Paint(ui.Bad, "failed: "+known(upgrade.Failure.Reason))
		}
		fields = append(fields, ui.Field{Label: "Rolling upgrade", Value: value})
	}
	if blueGreen := o.BlueGreen; blueGreen != nil {
		fields = append(
			fields,
			ui.Field{Label: "Blue/green upgrade", Value: known(blueGreen.Phase) + " · target " + known(blueGreen.GreenVersion)},
		)
	}
	if restore := o.LegacyRestore; restore != nil {
		fields = append(fields, ui.Field{Label: "Restore restart", Value: known(restore.Name) + " · completed " +
			render.Timestamp(restore.RestartCompletedAt, reference)})
	}
	return fields
}

func controllerErrors(o *evidence.Observation, verbose bool) []ui.Field {
	fields := []ui.Field{}
	for _, item := range []struct {
		label string
		value *evidence.ControllerError
	}{{"Workload errors", o.WorkloadError}, {"Admin op errors", o.AdminOpsError}} {
		switch {
		case item.value != nil:
			value := ui.Paint(ui.Bad, known(item.value.Reason))
			if item.value.At != "" {
				value += ui.Faint(" · " + item.value.At)
			}
			fields = append(fields, ui.Field{Label: item.label, Value: value})
		case verbose:
			fields = append(fields, ui.Field{Label: item.label, Value: "none reported"})
		}
	}
	return fields
}

func writeConditions(b *strings.Builder, conditions []evidence.Condition) {
	rows := [][]string{}
	for _, c := range conditions {
		current := "unknown"
		if c.GenerationCurrent != nil {
			current = map[bool]string{true: "current", false: "stale"}[*c.GenerationCurrent]
		}
		rows = append(rows, []string{
			c.Type, conditionStatus(c.Status), known(c.Reason),
			number(c.ObservedGeneration) + " (" + current + ")", known(c.LastTransitionTime),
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
	o := report.Observation
	b.WriteString("\n" + ui.Faint(fmt.Sprintf("Collected %s via %s · %s", o.CollectedAt.Format(time.RFC3339),
		report.Target.APIVersion, compatibility(o.Qualification))) + "\n")
	if verbose {
		identity := []string{}
		if report.Target.KubernetesCluster != "" {
			identity = append(identity, "Kubernetes cluster "+report.Target.KubernetesCluster)
		}
		if report.Target.UID != "" {
			identity = append(identity, "UID "+report.Target.UID)
		}
		if o.ResourceVersion != "" {
			identity = append(identity, "resource version "+o.ResourceVersion)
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

func version(o *evidence.Observation) string {
	switch {
	case o.ObservedVersion == "" && o.DesiredVersion == "":
		return ui.Paint(ui.Unknown, "not reported")
	case o.ObservedVersion == "":
		return o.DesiredVersion + ui.Faint(" desired · running version not reported")
	case o.DesiredVersion == "" || o.ObservedVersion == o.DesiredVersion:
		return o.ObservedVersion
	default:
		return o.ObservedVersion + " running · " + ui.Paint(ui.Info, o.DesiredVersion+" desired")
	}
}

func replicas(r evidence.Replicas) string {
	switch {
	case r.Ready == nil && r.Desired == nil:
		return ui.Paint(ui.Unknown, "not reported")
	case r.Ready == nil:
		return ui.Paint(ui.Unknown, "unknown") + " of " + number(r.Desired) + " ready"
	case r.Desired == nil:
		return number(r.Ready) + " ready" + ui.Faint(" · desired count not reported")
	case *r.Ready == *r.Desired:
		return ui.Paint(ui.Good, number(r.Ready)+" of "+number(r.Desired)+" ready")
	default:
		return ui.Paint(ui.Warn, number(r.Ready)+" of "+number(r.Desired)+" ready")
	}
}

func availability(c *evidence.Condition) string {
	if c == nil {
		return ui.Paint(ui.Unknown, "not reported")
	}
	value := conditionStatus(c.Status)
	if c.Reason != "" {
		value += " · " + c.Reason
	}
	switch {
	case c.GenerationCurrent == nil:
		value += ui.Faint(" · generation acknowledgement unknown")
	case !*c.GenerationCurrent:
		value += ui.Paint(ui.Warn, " · stale (generation "+number(c.ObservedGeneration)+")")
	}
	return value
}

func conditionStatus(status string) string {
	switch status {
	case "True":
		return ui.Paint(ui.Good, "True")
	case "False":
		return ui.Paint(ui.Bad, "False")
	case "":
		return ui.Paint(ui.Unknown, "not reported")
	default:
		return ui.Paint(ui.Unknown, status)
	}
}

func generation(o *evidence.Observation) string {
	switch {
	case o.GenerationCurrent == nil:
		return number(o.Generation) + ui.Faint(" · operator acknowledgement unknown")
	case *o.GenerationCurrent:
		return number(o.Generation) + ui.Faint(" · observed by the operator")
	default:
		return ui.Paint(ui.Warn, number(o.Generation)+" · operator has observed "+number(o.ObservedGeneration))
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

func breakGlass(glass *evidence.BreakGlass) string {
	switch {
	case glass.Active == nil:
		return ui.Paint(ui.Unknown, "state unknown")
	case *glass.Active:
		value := ui.Paint(ui.Bad, "active")
		if glass.Reason != "" {
			value += " · " + glass.Reason
		}
		return value
	default:
		return "inactive"
	}
}

func compatibility(qualification string) string {
	if qualification == "" || qualification == "unqualified" {
		return "operator release not qualified; known v1alpha1 fields only"
	}
	return qualification
}

func known(value string) string {
	if value == "" {
		return "not reported"
	}
	return value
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
