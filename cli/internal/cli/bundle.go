package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"
	"github.com/kubebao/openbao-operator-cli/clikit/commandline"
	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/buildinfo"
	"github.com/kubebao/openbao-operator/cli/internal/bundle"
	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/render"
)

type bundleResult struct {
	envelope
	Findings           []doctor.Finding `json:"findings"`
	FormatVersion      string           `json:"formatVersion"`
	OutputFile         string           `json:"-"`
	CollectionResult   string           `json:"collectionResult"`
	DiagnosticComplete bool             `json:"diagnosticComplete"`
}

func newBundleCommand(info buildinfo.Info, term *terminal) *cobra.Command {
	options := term.access(info)
	var output, outputFile string
	overwrite := false
	var maxBackupAge time.Duration
	command := &cobra.Command{
		Use:   "support-bundle [NAME] --output-file FILE",
		Short: "Save diagnostic evidence to a local archive",
		Long: "Collect the same read-only evidence as doctor and write it to a private local archive,\n" +
			"together with the findings and a readable summary.\n\n" +
			"Logs and Secrets are not collected. Review resource names and metadata before sharing\n" +
			"the archive. Diagnose it offline with doctor --bundle.",
		Example: "  kubebao cluster support-bundle prod -n security --output-file prod-support.tar.gz\n" +
			"  kubebao cluster doctor --bundle prod-support.tar.gz",
		Args: cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := command.Context().Err(); err != nil {
				return err
			}
			if err := validateBackupAge(command, maxBackupAge); err != nil {
				return err
			}
			if err := term.selectCluster(&options, args); err != nil {
				return err
			}
			if err := bundle.CheckOutput(outputFile, overwrite); err != nil {
				return err
			}
			path, err := bundle.OutputPath(outputFile)
			if err != nil {
				return errors.New("cannot resolve output file")
			}
			client, err := collect.NewClient(options)
			if err != nil {
				return err
			}
			if err := command.Context().Err(); err != nil {
				return err
			}
			snapshot := client.CollectDiagnostic(command.Context())
			policy := diagnosticPolicy(snapshot, maxBackupAge)
			stored := bundle.New(snapshot, policy, info, options.RequestTimeout)
			analysis, err := doctor.Analyze(stored.Snapshot(), policy)
			if err != nil {
				return errors.New("cannot analyze support bundle evidence")
			}
			// Cancellation ends collection. A separate bounded finalization window
			// preserves already captured evidence after an interrupt.
			finish, cancel := context.WithTimeout(context.WithoutCancel(command.Context()), 10*time.Second)
			defer cancel()
			if err := bundle.Write(finish, path, stored, overwrite); err != nil {
				return err
			}
			result := bundleResult{
				envelope:           newEnvelope("cluster support-bundle", scopeFrom(snapshot.Read), snapshot.ResultCode),
				FormatVersion:      stored.Manifest.FormatVersion,
				OutputFile:         path,
				CollectionResult:   snapshot.ResultCode,
				DiagnosticComplete: analysis.Complete,
			}
			result.Findings = analysis.Findings
			result.addCoverage(analysis.Coverage)
			if snapshot.ResultCode != "completed" {
				result.ResultCode, result.ExitCode = "partial", 3
			}
			if output == "json" {
				if err := kit.WriteJSON(command.OutOrStdout(), result); err != nil {
					return err
				}
			} else if err := writeBundleText(term.stdout(command), result, term.entry); err != nil {
				return err
			}
			if result.ExitCode != 0 {
				return term.delivered(commandResult{code: result.ExitCode, message: "partial support bundle saved"})
			}
			return nil
		},
	}
	addKubernetesFlags(command, &options)
	addBackupAgeFlag(command, &maxBackupAge)
	kit.StringOnce(command, &outputFile, "output-file", "", "Local archive destination (required)")
	command.Flags().BoolVar(&overwrite, "overwrite", false, "Replace an existing regular output file")
	kit.OutputFlag(command, &output)
	return command
}

func writeBundleText(output *ui.Output, result bundleResult, entry string) error {
	var b strings.Builder
	if result.ExitCode == 0 {
		b.WriteString(ui.Status(ui.Good, "Support bundle written") + "\n")
	} else {
		b.WriteString(ui.Status(ui.Warn, "Partial support bundle written") + "\n")
		b.WriteString("  The cluster " + render.TargetResult(result.CollectionResult) + ". The bundle keeps the evidence that was read.\n")
	}
	if result.Target.DeclaredTarget != "" {
		b.WriteString(ui.Faint("  Target "+result.Target.DeclaredTarget) + "\n")
	}
	diagnosis := "complete"
	if !result.DiagnosticComplete {
		diagnosis = "incomplete"
	}
	b.WriteString("\n" + ui.Fields([]ui.Field{
		{Label: "File", Value: commandline.Clean(result.OutputFile)},
		{Label: "Collection", Value: ui.Humanize(result.CollectionResult)},
		{Label: "Diagnosis", Value: diagnosis},
	}, "  "))
	b.WriteString("\n" + ui.Wrap("Logs and Secrets are not included. Review resource names and metadata before sharing.",
		output.Width(), "  ") + "\n")
	b.WriteString(
		ui.NextCommand("Diagnose offline:", render.FileCommand(entry, "doctor", "--bundle", result.OutputFile), "  "),
	)
	if _, err := output.WriteString(b.String()); err != nil {
		return fmt.Errorf("write support bundle result: %w", err)
	}
	return nil
}
