package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/doctor"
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

func clusterCheck(snapshot evidence.Snapshot, requirement diagnose.Requirement) checkReport {
	report := checkReport{
		envelope: newEnvelope("cluster check", scopeFrom(snapshot), snapshot.ResultCode), Requirement: requirement,
		Selected: selectedRevision{UID: snapshot.Target.UID},
	}
	if report.ExitCode == 1 {
		return report
	}
	capture := snapshot.NormalizedEvidence
	if report.ExitCode != 0 || capture == nil || len(capture.Clusters) != 1 || capture.Clusters[0].Observation == nil {
		if report.ExitCode == 0 {
			report.incomplete("cluster_missing")
		} else {
			report.incomplete(report.Reason)
		}
		return report
	}
	cluster := capture.Clusters[0].Observation
	report.Selected.Generation = cluster.Generation.Value
	if digest := cluster.Backup.SnapshotDigest; requirement == diagnose.RequireLatestBackupTested &&
		digest.State == shared.ValueReported && digest.Value != nil && shared.ValidSnapshotDigest(*digest.Value) {
		report.Selected.SnapshotDigest = *digest.Value
	}
	report.Observation = snapshot.Observation
	report.assess(diagnose.CheckCluster(*cluster, requirement))
	return report
}

func numberOrUnknown(n *int64) string {
	if n == nil {
		return "unknown"
	}
	return strconv.FormatInt(*n, 10)
}

func clusterCheckFields(r checkReport, verbose bool) []render.Field {
	o := r.Observation
	if o == nil {
		return nil
	}
	fields := []render.Field{{Label: "Generation", Value: numberOrUnknown(o.Generation) +
		" · operator observed " + numberOrUnknown(o.ObservedGeneration)}}
	if r.Requirement == diagnose.RequireAvailable {
		status := "not reported"
		if c := o.Available; c != nil {
			status = c.Status + " · generation " + numberOrUnknown(c.ObservedGeneration)
			if c.Reason != "" {
				status += " · " + c.Reason
			}
		}
		fields = append(fields, render.Field{Label: "Available", Value: status})
	} else if o.Backup != nil {
		fields = append(fields, render.RestoreTestFields(o.Backup.RestoreTest)...)
		if verbose && r.Selected.SnapshotDigest != "" {
			fields = append(fields, render.Field{Label: "Selected digest", Value: r.Selected.SnapshotDigest})
		}
	}
	if verbose {
		fields = append(fields, render.Field{Label: "Cluster UID", Value: r.Target.UID})
	}
	return fields
}

func writeCheckText(out *render.Output, r checkReport, verbose bool) error {
	var b strings.Builder
	b.WriteString(render.TargetHeading(firstNonEmpty(r.Target.Kind, "OpenBaoCluster"), r.Target.Target) + "\n")
	tone, word := render.Unknown, "Incomplete"
	switch r.ExitCode {
	case 0:
		tone, word = render.Good, "Satisfied"
	case 1:
		tone, word = render.Bad, "Target unavailable"
	case 2:
		tone, word = render.Bad, "Unmet"
	}
	reason := checkReason(r)
	title := word + " · " + string(r.Requirement)
	b.WriteString("\n" + render.Wrap(render.Status(tone, title), out.Width(), "") + "\n")
	if reason != "" {
		b.WriteString(render.Wrap(reason, out.Width(), "  ") + "\n")
	}
	if r.WaitResult == "timeout" {
		b.WriteString(render.Wrap("The wait deadline expired. This is the last observation.", out.Width(), "  ") + "\n")
	}
	writeGaps(&b, r.MissingEvidence, out.Width())
	writeCheckFindings(&b, r.Findings, out.Width(), verbose)
	b.WriteString("\n" + render.Fields(clusterCheckFields(r, verbose), "  "))
	b.WriteString(render.CollectionTable(r.Collection, verbose, "  "))
	if verbose {
		b.WriteString(
			render.Wrap("This check uses the cluster report. It does not test serving health, backup age, or application recovery.",
				out.Width(), "  ") + "\n",
		)
	}
	switch {
	case r.Reason == "not_found" || r.Reason == "resource_deleted" || r.Reason == "resource_replaced":
		b.WriteString(render.NextCommand("Check the namespace and list clusters", render.ClusterCommand(r.Target.Target, "list"), "  "))
	case strings.HasSuffix(r.Reason, "_denied"):
		b.WriteString(render.Wrap("Check -n [NAME] or ask the administrator for read access.", out.Width(), "  ") + "\n")
	case r.ExitCode > 1:
		next := render.ClusterCommand(r.Target.Target, "doctor", r.Target.Name)
		b.WriteString(render.NextCommand("Diagnose the cluster and its workloads", next, "  "))
	}
	if _, err := out.WriteString(b.String()); err != nil {
		return fmt.Errorf("write check: %w", err)
	}
	return nil
}

func checkReason(r checkReport) string {
	switch r.Reason {
	case "available":
		return "The operator reports Available=True for the current generation."
	case "unavailable":
		return "The operator reports Available=False for the current generation."
	case "cluster_generation_unconfirmed":
		return "The operator has not acknowledged the current cluster generation."
	case "available_generation_unconfirmed":
		return "The Available condition does not acknowledge the current generation."
	case "available_missing", "available_unknown":
		return "The operator has not reported a definite Available condition."
	case "latest_backup_tested":
		return "The last completed restore test passed on the latest reported snapshot."
	case "restore_test_failed":
		return "The last completed restore test failed."
	case "snapshot_mismatch":
		return "The tested snapshot differs from the latest reported backup."
	case "latest_digest_unconfirmed", "tested_digest_unconfirmed":
		return "The latest backup and the completed test must both report valid, full snapshot digests."
	case "restore_test_outcome_unconfirmed":
		return "The operator has not reported a completed test with a known outcome."
	case "generation_changed":
		return "The selected generation " + numberOrUnknown(r.Selected.Generation) + " changed. Inspect the new revision."
	case "snapshot_digest_changed":
		return "The latest backup digest changed during the wait. Inspect the new backup."
	case "resource_deleted", "resource_replaced", "not_found", "ambiguous_api_group":
		return "The cluster " + render.TargetResult(r.Reason) + "."
	case "interrupted":
		return "Observation was interrupted."
	default:
		return render.Humanize(r.Reason)
	}
}

func writeCheckFindings(b *strings.Builder, findings []doctor.Finding, width int, verbose bool) {
	for _, f := range findings {
		tone := render.Warn
		if f.Severity == doctor.Error {
			tone = render.Bad
		}
		item := render.Item(tone, f.Description, width, "  ")
		if render.Width(item)+2+render.Width(f.RuleID) <= width {
			item += "  " + render.Faint(f.RuleID)
		} else {
			item += "\n    " + render.Faint(f.RuleID)
		}
		b.WriteString(item + "\n")
		if verbose && len(f.Evidence) > 0 {
			b.WriteString(render.Indent(render.Parts(width-4, f.Summary, f.Evidence[0].Field), "    ") + "\n")
		}
	}
}

func writeGaps(b *strings.Builder, missing []string, width int) {
	if len(missing) == 0 {
		return
	}
	labels := make([]string, len(missing))
	for index, reason := range missing {
		labels[index] = render.Humanize(reason)
	}
	b.WriteString(render.Wrap("Gaps · "+strings.Join(labels, ", "), width, "  ") + "\n")
}
