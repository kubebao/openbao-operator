package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/doctor"
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/cli/internal/render"
	"github.com/kubebao/openbao-operator/cli/internal/status"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// Process results belong to command envelopes, not normalized evidence or pure analysis.
type snapshotReport struct {
	evidence.Snapshot
	ExitCode       int    `json:"exitCode"`
	ValidationPath string `json:"validationPath,omitempty"`
}
type statusReport struct {
	snapshotReport
	reportSummary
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
	result := newEnvelope("cluster doctor", scopeFrom(snapshot), snapshot.ResultCode)
	result.Findings = analyzed.Findings
	result.addCoverage(analyzed.Coverage)
	if result.ExitCode == 0 && (err != nil || !analyzed.Complete) {
		result.incomplete("diagnosis_incomplete")
	}
	result.applyThreshold(threshold)
	return diagnosticReport{
		Report: analyzed, resultInfo: result.resultInfo, reportScope: result.reportScope,
		Source: "live", FailureThreshold: threshold, ResultCode: result.ResultCode, ExitCode: result.ExitCode,
		Evidence: snapshotReport{Snapshot: analyzed.Evidence, ExitCode: collectionExitCode(snapshot.ResultCode)},
	}
}

func diagnosticPolicy(snapshot evidence.Snapshot, maxBackupAge time.Duration) diagnose.Policy {
	return doctor.WithBackupAge(doctor.Policy(snapshot), maxBackupAge)
}

func writeJSON(writer io.Writer, value any) error {
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		return fmt.Errorf("write command JSON: %w", err)
	}
	return nil
}

func writeStatus(output *render.Output, report statusReport, format string, verbose bool) error {
	if format == "json" {
		return writeJSON(output.Unstyled(), report)
	}
	return status.WriteText(output, report.Snapshot, status.TextOptions{
		Verbose: verbose, Incomplete: report.ExitCode == 3, ValidationPath: report.ValidationPath, Width: output.Width(),
	})
}

func writeWatchHeader(output *render.Output, interval time.Duration) error {
	if err := output.ClearScreen(); err != nil {
		return err
	}
	_, err := output.WriteString(render.Faint(fmt.Sprintf("Every %s · %s · Ctrl+C to stop", interval,
		time.Now().Format(time.TimeOnly))) + "\n\n")
	return err
}

func writeDiagnostic(output *render.Output, report diagnosticReport, format string, verbose bool) error {
	if format == "json" {
		return writeJSON(output.Unstyled(), report)
	}
	return doctor.WriteText(output, report.Report, report.ResultCode, doctor.TextOptions{
		Verbose: verbose, Offline: report.Source == "bundle", Width: output.Width(),
	})
}

func makeStatusReport(snapshot evidence.Snapshot) statusReport {
	var path string
	var analysis doctor.Report
	if snapshot.Observation != nil {
		var err error
		analysis, err = doctor.Analyze(snapshot, doctor.StatusPolicy(snapshot.CompletedAt))
		if err != nil {
			snapshot.ResultCode = "invalid_resource"
			snapshot.NormalizedEvidence = nil
			var invalid *shared.ValidationError
			if errors.As(err, &invalid) {
				path = invalid.Path
			}
		} else {
			snapshot.Observation.Attention = doctor.StatusAttention(analysis)
		}
	}
	outcome := summary("cluster status", snapshot.ResultCode, snapshot.Collection)
	outcome.Findings = append(outcome.Findings, analysis.Findings...)
	outcome.addCoverage(analysis.Coverage)
	return statusReport{
		snapshotReport: snapshotReport{Snapshot: snapshot, ExitCode: collectionExitCode(snapshot.ResultCode), ValidationPath: path},
		reportSummary:  outcome,
	}
}
