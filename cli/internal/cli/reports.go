package cli

import (
	"errors"
	"time"

	kit "github.com/kubebao/openbao-operator-cli/clikit/command"
	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/collect"
	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/status"
	"github.com/kubebao/openbao-operator/client/diagnose"
)

// Process results belong to command envelopes, not normalized evidence or pure analysis.
type snapshotReport struct {
	evidence.Snapshot
	ExitCode int `json:"exitCode"`
}

type statusReport struct {
	status.View
	resultInfo
	ExitCode       int    `json:"exitCode"`
	ValidationPath string `json:"validationPath,omitempty"`
}

type diagnosticReport struct {
	doctor.Report
	resultInfo
	reportScope
	Source           string         `json:"source"`
	FailureThreshold string         `json:"failureThreshold"`
	ResultCode       string         `json:"resultCode"`
	ExitCode         int            `json:"exitCode"`
	Evidence         snapshotReport `json:"evidence"`
}

func collectionExitCode(code string) int {
	switch code {
	case "completed":
		return 0
	case "not_found", "ambiguous_api_group", "invalid_input":
		return 1
	default:
		return 3
	}
}

func parseFailureThreshold(value string) error {
	switch value {
	case "none", "info", "warning", "error":
		return nil
	default:
		return errors.New("failure threshold must be info, warning, error, or none")
	}
}

func findingFails(severity doctor.Severity, threshold string) bool {
	rank := map[string]int{"info": 1, "warning": 2, "error": 3}
	return threshold != "none" && rank[string(severity)] >= rank[threshold]
}

func diagnosticResultWithPolicy(snapshot evidence.Snapshot, threshold string, policy diagnose.Policy) diagnosticReport {
	analyzed, err := doctor.Analyze(snapshot, policy)
	result := newEnvelope("cluster doctor", scopeFrom(snapshot.Read), snapshot.ResultCode)
	result.addCoverage(analyzed.Coverage)
	if result.ExitCode == 0 && (err != nil || !analyzed.Complete) {
		result.incomplete("diagnosis_incomplete")
	}
	result.applyThreshold(threshold, analyzed.Findings)
	return diagnosticReport{
		Report: analyzed, resultInfo: result.resultInfo, reportScope: result.reportScope,
		Source: "live", FailureThreshold: threshold, ResultCode: result.ResultCode, ExitCode: result.ExitCode,
		Evidence: snapshotReport{Snapshot: analyzed.Evidence, ExitCode: collectionExitCode(snapshot.ResultCode)},
	}
}

func diagnosticPolicy(snapshot evidence.Snapshot, maxBackupAge time.Duration) diagnose.Policy {
	return doctor.WithBackupAge(doctor.Policy(snapshot), maxBackupAge)
}

func writeStatus(output *ui.Output, report statusReport, format string, verbose bool) error {
	if format == "json" {
		return kit.WriteJSON(output.Unstyled(), report)
	}
	return status.WriteText(output, report.View, status.TextOptions{
		Verbose: verbose, Incomplete: report.ExitCode == 3, ValidationPath: report.ValidationPath, Width: output.Width(),
	})
}

func writeDiagnostic(output *ui.Output, report diagnosticReport, format string, verbose bool) error {
	if format == "json" {
		return kit.WriteJSON(output.Unstyled(), report)
	}
	return doctor.WriteText(output, report.Report, report.ResultCode, doctor.TextOptions{
		Verbose: verbose, Offline: report.Source == "bundle", Width: output.Width(),
	})
}

func makeStatusReport(source collect.ClusterRead) statusReport {
	report := statusReport{View: status.View{Read: source.Read}}
	if source.Cluster != nil || source.ResultCode == "completed" {
		report.Observation, report.ValidationPath = evidence.Inspect(source.Cluster, source.CompletedAt)
		if report.ValidationPath != "" {
			report.ResultCode = "invalid_resource"
		}
	}
	report.ExitCode = collectionExitCode(report.ResultCode)
	report.resultInfo = summary("cluster status", report.ResultCode, report.Collection)
	return report
}
