package cli

import (
	"time"

	"github.com/spf13/cobra"

	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/operations"
)

type controlMetadata struct {
	reportInterval
	reportSummary
}

func controlInfo(command *cobra.Command, started time.Time, result string, code int, reads []evidence.Step,
	assessment *operations.Assessment,
) controlMetadata {
	metadata := controlMetadata{
		reportInterval: reportInterval{started, time.Now().UTC()},
		reportSummary:  summary(commandName(command), "completed", reads),
	}
	metadata.Reason = result
	if code == 3 {
		if assessment != nil {
			for _, reason := range control.OrderedReasons(assessment) {
				metadata.missing(string(reason))
			}
		}
		if len(metadata.MissingEvidence) > 0 {
			metadata.Reason = metadata.MissingEvidence[0]
		} else {
			metadata.missing(result)
		}
	}
	return metadata
}

func writeControlJSON(command *cobra.Command, started time.Time, report control.Report) error {
	metadata := controlInfo(command, started, report.ResultCode, report.ExitCode, report.Collection, report.Assessment)
	return writeJSON(command.OutOrStdout(), struct {
		controlMetadata
		control.Report
	}{metadata, report})
}

func writeRestartJSON(command *cobra.Command, started time.Time, report control.RestartReport) error {
	metadata := controlInfo(command, started, report.ResultCode, report.ExitCode, report.Collection, report.Assessment)
	if len(report.Blockers) != 0 {
		metadata.Reason = string(report.Blockers[0])
		if report.ResultCode == "restart_blocked" {
			metadata.MissingEvidence = []string{}
			for _, b := range report.Blockers {
				switch b {
				case operations.RestartGenerationUnconfirmed, operations.RestartPauseUnknown, operations.RestartStrategyUnknown,
					operations.RestartBlueGreenUnknown, operations.RestartOperationLockUnknown, operations.RestartRestoreHoldUnknown,
					operations.RestartBreakGlassUnknown:
					metadata.missing(string(b))
				}
			}
		}
	}
	return writeJSON(command.OutOrStdout(), struct {
		controlMetadata
		control.RestartReport
	}{metadata, report})
}

func finishControl(
	cmd *cobra.Command,
	term *terminal,
	started time.Time,
	report control.Report,
	options control.Options,
	output string,
) error {
	var err error
	if output == "json" {
		err = writeControlJSON(cmd, started, report)
	} else {
		out := term.stdout(cmd)
		err = control.WriteText(out, report, options, control.TextOptions{Width: out.Width()})
	}
	if err != nil {
		return err
	}
	return term.delivered(reportResult(cmd.Name(), report.ResultCode, report.ExitCode))
}

func finishRestart(cmd *cobra.Command, term *terminal, started time.Time, report control.RestartReport, output string) error {
	var err error
	if output == "json" {
		err = writeRestartJSON(cmd, started, report)
	} else {
		out := term.stdout(cmd)
		err = control.WriteRestartText(out, report, control.TextOptions{Width: out.Width()})
	}
	if err != nil {
		return err
	}
	return term.delivered(reportResult(cmd.Name(), report.ResultCode, report.ExitCode))
}
