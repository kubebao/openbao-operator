package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

func newClusterCheck(info buildinfo.Info, term *terminal) *cobra.Command {
	access := term.access(info)
	var options checkOptions
	command := &cobra.Command{
		Use: "check [NAME] --require available|latest-backup-tested", Short: "Check availability or the last completed restore test",
		Long: "Read only the selected OpenBaoCluster after API discovery. Availability requires a current\n" +
			"Available condition and cluster acknowledgement. The backup check compares the full digest\n" +
			"of the last completed restore test with the latest reported snapshot. A wait pins the UID,\n" +
			"generation and selected digest. Exit 2 means unmet. Exit 3 means incomplete.",
		Example: "  kubebao cluster check prod -n security --require available --wait --wait-timeout 2m\n" +
			"  kubebao cluster check prod -n security --require latest-backup-tested -o json",
		Args: cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := options.validate(command); err != nil {
				return err
			}
			client, err := term.live(access, args)
			if err != nil {
				return err
			}
			return options.run(command, term, func(ctx context.Context) checkReport {
				return clusterCheck(client.Collect(ctx), diagnose.Requirement(options.requirement))
			})
		},
	}
	addKubernetesFlags(command, &access)
	options.addFlags(command, diagnose.RequireAvailable, diagnose.RequireLatestBackupTested)
	return command
}

func clusterCheck(snapshot collect.ClusterRead, requirement diagnose.Requirement) checkReport {
	report := checkReport{
		envelope: newEnvelope("cluster check", scopeFrom(snapshot.Read), snapshot.ResultCode), Requirement: requirement,
		Selected: selectedRevision{UID: snapshot.Target.UID}, Findings: []evidence.Attention{},
	}
	report.SchemaVersion = "v2"
	if report.ExitCode == 1 {
		return report
	}
	cluster := snapshot.Cluster
	if report.ExitCode != 0 || cluster == nil {
		if report.ExitCode == 0 {
			report.incomplete("cluster_missing")
		} else {
			report.incomplete(report.Reason)
		}
		return report
	}
	report.Selected.Generation = cluster.Generation.Value
	if digest := cluster.Backup.SnapshotDigest.Reported(); requirement == diagnose.RequireLatestBackupTested &&
		shared.ValidSnapshotDigest(digest) {
		report.Selected.SnapshotDigest = digest
	}
	report.cluster = cluster
	if requirement == diagnose.RequireLatestBackupTested {
		report.RestoreTest = evidence.SummarizeRestoreTest(cluster.Backup)
	}
	report.assess(diagnose.CheckCluster(*cluster, requirement))
	return report
}

func numberOrUnknown(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return strconv.FormatInt(*n, 10)
}

func clusterCheckFields(r checkReport, verbose bool) []ui.Field {
	if r.cluster == nil {
		return nil
	}
	o := r.cluster
	fields := []ui.Field{{Label: "Generation", Value: numberOrUnknown(o.Generation.Value) +
		" · operator observed " + numberOrUnknown(o.ObservedGeneration.Value)}}
	if r.Requirement == diagnose.RequireAvailable {
		status := "not reported"
		if c := o.Conditions.Find("Available"); c != nil {
			status = string(c.Status) + " · generation " + numberOrUnknown(c.ObservedGeneration.Value)
			if reason := c.Reason.Reported(); reason != "" {
				status += " · " + reason
			}
		}
		fields = append(fields, ui.Field{Label: "Available", Value: status})
	} else if o.Backup.State == shared.ObjectReported {
		fields = append(fields, render.RestoreTestFields(r.RestoreTest)...)
		if verbose && r.Selected.SnapshotDigest != "" {
			fields = append(fields, ui.Field{Label: "Selected digest", Value: r.Selected.SnapshotDigest})
		}
	}
	if verbose {
		fields = append(fields, ui.Field{Label: "Cluster UID", Value: r.Target.UID})
	}
	return fields
}

func writeCheckText(out *ui.Output, r checkReport, verbose bool) error {
	var b strings.Builder
	b.WriteString(render.TargetHeading(firstNonEmpty(r.Target.Kind, "OpenBaoCluster"), r.Target.Target) + "\n")
	tone, word := checkTitle(r.ExitCode)
	reason := checkReason(r)
	title := word + " · " + string(r.Requirement)
	b.WriteString("\n" + ui.Wrap(ui.Status(tone, title), out.Width(), "") + "\n")
	if reason != "" {
		b.WriteString(ui.Wrap(reason, out.Width(), "  ") + "\n")
	}
	if r.WaitResult == "timeout" {
		b.WriteString(ui.Wrap("The wait deadline expired. This is the last observation.", out.Width(), "  ") + "\n")
	}
	writeGaps(&b, r.MissingEvidence, out.Width())
	for _, f := range r.Findings {
		if f.Summary != reason && r.Requirement != diagnose.RequireAvailable {
			b.WriteString(ui.Item(ui.Warn, f.Summary, out.Width(), "  ") + "\n")
		}
		b.WriteString("  " + ui.Faint(string(f.Rule)) + "\n")
	}
	b.WriteString("\n" + ui.Fields(clusterCheckFields(r, verbose), "  "))
	b.WriteString(render.CollectionTable(r.Collection, verbose, "  "))
	if verbose {
		b.WriteString(
			ui.Wrap("This check uses the cluster report. It does not test serving health, backup age, or application recovery.",
				out.Width(), "  ") + "\n",
		)
	}
	switch {
	case r.Reason == "not_found" || r.Reason == "resource_deleted" || r.Reason == "resource_replaced":
		b.WriteString(ui.NextCommand("Check the namespace and list clusters", render.ClusterCommand(r.Target.Target, "list"), "  "))
	case strings.HasSuffix(r.Reason, "_denied"):
		b.WriteString(ui.Wrap("Check -n [NAME] or ask the administrator for read access.", out.Width(), "  ") + "\n")
	case r.ExitCode > 1:
		next := render.ClusterCommand(r.Target.Target, "doctor", r.Target.Name)
		b.WriteString(ui.NextCommand("Diagnose the cluster and its workloads", next, "  "))
	}
	if _, err := out.WriteString(b.String()); err != nil {
		return fmt.Errorf("write check: %w", err)
	}
	return nil
}

func checkTitle(code int) (ui.Tone, string) {
	switch code {
	case 0:
		return ui.Good, "Satisfied"
	case 1:
		return ui.Bad, "Target unavailable"
	case 2:
		return ui.Bad, "Unmet"
	default:
		return ui.Unknown, "Incomplete"
	}
}

var checkMessages = map[string]string{
	"available":                        "The operator reports Available=True for the current generation.",
	"unavailable":                      "The operator reports Available=False for the current generation.",
	"cluster_generation_unconfirmed":   "The operator has not acknowledged the current cluster generation.",
	"available_generation_unconfirmed": "The Available condition does not acknowledge the current generation.",
	"latest_backup_tested":             "The last completed restore test passed on the latest reported snapshot.",
	"restore_test_failed":              "The last completed restore test failed.",
	"snapshot_mismatch":                "The last completed restore test used a different snapshot.",
	"restore_test_outcome_unconfirmed": "The operator has not reported a completed test with a known outcome.",
	"available_time_inconsistent":      "The Available condition has an invalid or future transition time.",
	"backup_time_inconsistent":         "The backup or restore test has an invalid or future completion time.",
	"snapshot_digest_changed":          "The latest backup digest changed during the wait. Inspect the new backup.",
	"interrupted":                      "Observation was interrupted.",
}

func checkReason(r checkReport) string {
	if message := checkMessages[r.Reason]; message != "" {
		return message
	}
	switch r.Reason {
	case "available_missing", "available_unknown":
		return "The operator has not reported a definite Available condition."
	case "latest_digest_unconfirmed", "tested_digest_unconfirmed":
		return "The latest backup and the completed test must both report valid, full snapshot digests."
	case "generation_changed":
		return "The selected generation " + numberOrUnknown(r.Selected.Generation) + " changed. Inspect the new revision."
	case "resource_deleted", "resource_replaced", "not_found", "ambiguous_api_group":
		return "The cluster " + render.TargetResult(r.Reason) + "."
	default:
		return ui.Humanize(r.Reason)
	}
}

func writeGaps(b *strings.Builder, missing []string, width int) {
	if len(missing) == 0 {
		return
	}
	labels := make([]string, len(missing))
	for index, reason := range missing {
		labels[index] = ui.Humanize(reason)
	}
	b.WriteString(ui.Wrap("Gaps · "+strings.Join(labels, ", "), width, "  ") + "\n")
}
