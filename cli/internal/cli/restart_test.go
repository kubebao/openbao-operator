package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/operations"

	"github.com/kubebao/openbao-operator/cli/internal/control"
)

type restartResult struct {
	control.Report
	Plan *operations.RestartPlan `json:"plan,omitempty"`
}

func executeRestart(t *testing.T, fixture *restartFixture, args ...string) (int, restartResult) {
	t.Helper()
	server := fixture.server(t, true)
	args = controlArgs(t, statusConfig(t, server.URL), fixture.group, args...)
	args = append(args, "--request-timeout", "5s", "-o", "json")
	var stdout, stderr bytes.Buffer
	code := direct(context.Background(), args, &stdout, &stderr)
	var report restartResult
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid restart report: %v; stdout=%s stderr=%s", err, &stdout, &stderr)
	}
	if strings.Contains(stdout.String()+stderr.String(), "PRIVATE_RESTART_CANARY") {
		t.Fatal("restart leaked provider or unapproved field text")
	}
	return code, report
}

func TestRestartSubmissionIsGuardedAndScoped(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"kubebao.org", "openbao.org"} {
		for _, runtime := range []string{"absent", "null", "object"} {
			t.Run(group+"/"+runtime, func(t *testing.T) {
				f := &restartFixture{group: group, runtime: runtime}
				if runtime == "object" {
					f.marker = "earlier"
				}
				code, report := executeRestart(t, f, "restart", "prod")
				if code != 0 || report.Submission == nil || report.Submission.Outcome != control.OutcomeAccepted ||
					report.Assessment != nil || report.Target.APIGroup != group || report.Target.UID != "cluster" ||
					f.patches.Load() != 1 || f.workloadRequests.Load() != 0 || report.Plan == nil {
					t.Fatalf("restart submission: code=%d report=%+v", code, report)
				}
			})
		}
	}
}

func TestRestartDryRunAndRejectionNeverWaitOrRetry(t *testing.T) {
	t.Parallel()
	f := &restartFixture{}
	code, report := executeRestart(t, f, "restart", "prod", "--dry-run")
	marker, generation := f.state()
	if code != 0 || report.Submission == nil || report.Submission.Outcome != control.OutcomeDryRunAccepted || marker != "" ||
		generation != 1 || f.workloadRequests.Load() != 0 {
		t.Fatal("restart dry-run persisted or collected rollout evidence")
	}
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusUnprocessableEntity} {
		f := &restartFixture{status: status}
		code, report := executeRestart(t, f, "restart", "prod", "--wait")
		if code != 1 || report.Submission == nil || report.Assessment != nil || f.patches.Load() != 1 || f.workloadRequests.Load() != 0 {
			t.Fatalf("restart rejection retried or waited: code=%d report=%+v", code, report)
		}
	}
}

func TestRestartWaitRetainsUnknownSubmission(t *testing.T) {
	t.Parallel()
	for _, unknown := range []bool{false, true} {
		f := &restartFixture{unknown: unknown}
		code, report := executeRestart(t, f, "restart", "prod", "--wait")
		want := control.OutcomeAccepted
		if unknown {
			want = control.OutcomeUnknown
		}
		marker, _ := f.state()
		if code != 0 || report.ResultCode != "observed" || report.Submission == nil || report.Submission.Outcome != want ||
			report.Assessment == nil || report.Assessment.State != operations.AssessmentObserved || f.patches.Load() != 1 ||
			marker != report.Plan.RestartAt || f.workloadRequests.Load() != 2 {
			t.Fatalf("restart wait: code=%d report=%+v", code, report)
		}
	}
	f := &restartFixture{unknown: true}
	code, report := executeRestart(t, f, "restart", "prod")
	if code != 3 || report.ResultCode != "unknown" || report.Assessment != nil || f.patches.Load() != 1 {
		t.Fatal("unknown restart without wait was treated as confirmed or retried")
	}
}

func TestRestartWaitCannotConfirmIncompleteRollouts(t *testing.T) {
	t.Parallel()
	for _, workload := range []string{"denied", "partial", "wrong-marker", "wrong-revision", "not-ready", "on-delete"} {
		t.Run(workload, func(t *testing.T) {
			t.Parallel()
			f := &restartFixture{workload: workload}
			started := time.Now()
			code, report := executeRestart(
				t,
				f,

				"restart",
				"prod",
				"--wait",
				"--wait-timeout",
				"1s",
				"--poll-interval",
				"5s",
			)
			if code != 3 || report.Assessment == nil || report.Assessment.State == operations.AssessmentObserved ||
				report.Submission == nil || report.Submission.Outcome != control.OutcomeAccepted || f.patches.Load() != 1 ||
				time.Since(started) > 3*time.Second {
				t.Fatalf("expected one accepted submission and an unconfirmed rollout: code=%d report=%+v", code, report)
			}
		})
	}
}

func TestRestartRejectsKnownBlockedClustersBeforeSubmission(t *testing.T) {
	t.Parallel()
	for _, f := range []*restartFixture{{paused: true}, {blueGreen: true}} {
		code, report := executeRestart(t, f, "restart", "prod", "--wait")
		if code != 3 || report.Submission != nil || f.patches.Load() != 0 || f.workloadRequests.Load() != 0 {
			t.Fatalf("known blocked target received restart: code=%d report=%+v", code, report)
		}
	}
}

func TestRestartPreservesMaintenanceWithoutTreatingItAsPause(t *testing.T) {
	t.Parallel()
	f := &restartFixture{maintenance: true}
	code, report := executeRestart(t, f, "restart", "prod", "--wait")
	if code != 0 || report.Assessment == nil || report.Assessment.State != operations.AssessmentObserved ||
		!f.maintenance || f.patches.Load() != 1 {
		t.Fatalf("maintenance changed or blocked an otherwise supported restart: code=%d report=%+v", code, report)
	}
}

func TestRestartWaitStopsOnTargetReplacement(t *testing.T) {
	t.Parallel()
	f := &restartFixture{replacement: true}
	code, report := executeRestart(t, f, "restart", "prod", "--wait")
	if code != 3 || report.ResultCode != "resource_replaced" || report.Submission.Outcome != control.OutcomeUnknown ||
		f.patches.Load() != 1 || f.workloadRequests.Load() != 0 {
		t.Fatalf("restart switched to a replacement: code=%d report=%+v", code, report)
	}
}

func TestRestartCancellationCannotSubmitOrRetry(t *testing.T) {
	t.Parallel()
	for _, duringWait := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &restartFixture{}
		if duringWait {
			f.cancelWorkload = cancel
		} else {
			cancel()
		}
		server := f.server(t, true)
		var stdout, stderr bytes.Buffer
		args := controlArgs(t, statusConfig(t, server.URL), f.group, "restart", "prod", "--wait", "-o", "json")
		code := direct(ctx, args, &stdout, &stderr)
		wantPatches, wantCode := int32(0), 1
		if duringWait {
			wantPatches, wantCode = 1, 3
		}
		if code != wantCode || f.patches.Load() != wantPatches {
			t.Fatalf("restart cancellation submitted or retried: code=%d patches=%d", code, f.patches.Load())
		}
	}
}

func TestRestartFlagsFailBeforeCredentialLoading(t *testing.T) {
	t.Parallel()
	for _, extra := range [][]string{{"--dry-run", "--wait"}, {"--poll-interval", "1ms"}, {"--wait-timeout", "0s"}, {"-o", "yaml"}} {
		args := append([]string{"restart", "prod", "--kubeconfig", "/does/not/exist"}, extra...)
		var stdout, stderr bytes.Buffer
		if code := direct(context.Background(), args, &stdout, &stderr); code != 1 || stdout.Len() != 0 ||
			strings.Contains(stderr.String(), "cannot load kubeconfig") {
			t.Fatalf("invalid restart flags loaded credentials: code=%d stderr=%s", code, &stderr)
		}
	}
}

func TestRestartTextAndOutputFailurePreserveSubmission(t *testing.T) {
	t.Parallel()
	f := &restartFixture{}
	server := f.server(t, true)
	args := controlArgs(t, statusConfig(t, server.URL), f.group, "restart", "prod", "--dry-run")
	var stdout, stderr bytes.Buffer
	if code := direct(context.Background(), args, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "Dry run: the API server would accept spec.runtime.restartAt = ") ||
		!strings.Contains(stdout.String(), "Submission  accepted in dry run, not persisted") ||
		strings.Contains(stdout.String(), "Observation") || strings.Contains(stdout.String(), "\x1b[") {
		t.Fatalf("restart text: stdout=%s stderr=%s", &stdout, &stderr)
	}
	if code := direct(context.Background(), args, failingWriter{}, &stderr); code != 1 || f.patches.Load() != 2 {
		t.Fatal("restart output failure retried or changed process result")
	}
}

func TestRestartTextSeparatesConfiguredMarkerAndWorkloadConvergence(t *testing.T) {
	t.Parallel()
	for _, workload := range []string{"", "not-ready"} {
		f := &restartFixture{workload: workload}
		server := f.server(t, true)
		var stdout, stderr bytes.Buffer
		args := controlArgs(
			t,
			statusConfig(t, server.URL),
			f.group,
			"restart",
			"prod",
			"--wait",
			"--wait-timeout",
			"1s",
			"--poll-interval",
			"5s",
		)
		code := direct(t.Context(), args, &stdout, &stderr)
		wantCode, convergence := 0, "yes"
		if workload != "" {
			wantCode, convergence = 3, "no"
		}
		if code != wantCode || !strings.Contains(stdout.String(), "Submission         accepted by the API server") ||
			!strings.Contains(stdout.String(), "Marker configured  yes") ||
			!strings.Contains(stdout.String(), "Rollout converged  "+convergence) {
			t.Fatalf("restart text merged distinct results: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
		}
	}
}
