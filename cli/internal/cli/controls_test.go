package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/control"
	"github.com/kubebao/openbao-operator/cli/internal/operations"
)

func controlArgs(t *testing.T, cfg, group string, args ...string) []string {
	t.Helper()
	args = append(args, "--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", group)
	if !slices.Contains(args, "--dry-run") {
		args = append(args, "--submit", "--request-file", filepath.Join(t.TempDir(), "request.json"))
	}
	return args
}

func executeControl(t *testing.T, fixture *controlFixture, args ...string) (int, control.Report) {
	t.Helper()
	server := fixture.server(t, true)
	args = controlArgs(t, statusConfig(t, server.URL), fixture.group, args...)
	args = append(args, "--request-timeout", "5s", "-o", "json")
	var stdout, stderr bytes.Buffer
	code := direct(context.Background(), args, &stdout, &stderr)
	var report control.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid control report: %v; stdout=%s stderr=%s", err, &stdout, &stderr)
	}
	if strings.Contains(stdout.String()+stderr.String(), "PRIVATE_CONTROL_CANARY") {
		t.Fatal("provider message leaked")
	}
	return code, report
}

func TestControlsSubmitOnlyTheSelectedFieldAndGroup(t *testing.T) {
	t.Parallel()
	for _, group := range []string{"kubebao.org", "openbao.org"} {
		commands := [][]string{
			{"pause", "prod"},
			{"resume", "prod"},
			{"maintenance", "enable", "prod"},
			{"maintenance", "disable", "prod"},
		}
		for _, args := range commands {
			fixture := &controlFixture{group: group, paused: args[0] == "resume"}
			code, report := executeControl(t, fixture, args...)
			if code != 0 || report.Submission == nil || report.Submission.Outcome != control.OutcomeAccepted ||
				report.Assessment != nil ||
				fixture.patches.Load() != 1 {
				t.Fatalf("control: code=%d report=%+v", code, report)
			}
			if report.Target.APIGroup != group || report.Target.UID != "cluster" {
				t.Fatal("target identity lost")
			}
		}
	}
}

func TestControlsDryRunAndRejectionDoNotWaitOrRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		want   control.Outcome
	}{
		{403, control.OutcomeDenied}, {409, control.OutcomeConflict}, {422, control.OutcomeInvalid},
	} {
		fixture := &controlFixture{status: tc.status}
		code, report := executeControl(t, fixture, "pause", "prod", "--wait")
		if code != 1 || report.Submission == nil || report.Submission.Outcome != tc.want || report.Assessment != nil ||
			fixture.patches.Load() != 1 {
			t.Fatalf("rejection: code=%d report=%+v", code, report)
		}
	}
	fixture := &controlFixture{}
	code, report := executeControl(t, fixture, "pause", "prod", "--dry-run")
	paused, _, generation := fixture.state()
	if code != 0 || report.Submission.Outcome != control.OutcomeDryRunAccepted || paused || generation != 1 {
		t.Fatal("dry-run persisted or lost hypothetical classification")
	}
}

func TestControlWaitSeparatesUnknownAcceptanceAndObservation(t *testing.T) {
	t.Parallel()
	fixture := &controlFixture{unknown: true}
	code, report := executeControl(t, fixture, "pause", "prod", "--wait")
	if code != 0 || report.ResultCode != "observed" || report.Submission.Outcome != control.OutcomeUnknown ||
		report.Assessment == nil || report.Assessment.State != operations.AssessmentObserved || fixture.patches.Load() != 1 {
		t.Fatalf("unknown submission: code=%d report=%+v", code, report)
	}
}

func TestDryRunLostResponseStaysHypothetical(t *testing.T) {
	t.Parallel()
	f := &controlFixture{unknown: true}
	server := f.server(t, true)
	cfg := statusConfig(t, server.URL)
	for _, format := range []string{"text", "json"} {
		args := controlArgs(t, cfg, f.group, "pause", "prod", "--dry-run", "-o", format)
		var out, diag bytes.Buffer
		code := direct(t.Context(), args, &out, &diag)
		if code != 3 || f.patches.Swap(0) != 1 {
			t.Fatalf("lost dry run: %d %s %s", code, &out, &diag)
		}
		if format == "text" {
			if !strings.Contains(out.String(), "Dry run outcome unknown") ||
				strings.Contains(out.String(), "may or may not have been applied") {
				t.Fatalf("possible persistence reported after dry run: %s", &out)
			}
		} else if !strings.Contains(out.String(), `"dryRun":true`) || !strings.Contains(out.String(), `"outcome":"unknown"`) {
			t.Fatalf("lost dry run mode: %s", &out)
		}
	}
}

func TestMaintenanceWaitRequiresWorkloadsAndNeverResumes(t *testing.T) {
	t.Parallel()
	for _, paused := range []bool{false, true} {
		fixture := &controlFixture{paused: paused}
		code, report := executeControl(t, fixture, "maintenance", "enable", "prod", "--wait")
		want := 0
		if paused {
			want = 3
		}
		actualPaused, maintenance, _ := fixture.state()
		if code != want || report.Assessment == nil || actualPaused != paused || !maintenance || fixture.patches.Load() != 1 {
			t.Fatalf("maintenance result: code=%d report=%+v", code, report)
		}
		if paused && (report.Assessment.State != operations.AssessmentBlocked || len(report.Warnings) != 1) {
			t.Fatal("paused propagation was not reported")
		}
	}
}

func TestUnknownSubmissionWithoutWaitRemainsUnknown(t *testing.T) {
	t.Parallel()
	fixture := &controlFixture{unknown: true}
	code, report := executeControl(t, fixture, "pause", "prod")
	if code != 3 || report.ResultCode != "unknown" || report.Assessment != nil || fixture.patches.Load() != 1 {
		t.Fatalf("unknown submission was retried or treated as failure: code=%d report=%+v", code, report)
	}
}

func TestControlCancellationBeforeCollectionCannotSubmit(t *testing.T) {
	t.Parallel()
	fixture := &controlFixture{}
	server := fixture.server(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr bytes.Buffer
	args := controlArgs(t, statusConfig(t, server.URL), fixture.group, "pause", "prod", "--wait", "-o", "json")
	code := direct(ctx, args, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || fixture.patches.Load() != 0 {
		t.Fatal("cancellation allowed a mutation")
	}
}

func TestMaintenanceDeniedWorkloadsCannotEstablishObservation(t *testing.T) {
	fixture := &controlFixture{deniedWorkloads: true}
	code, report := executeControl(
		t,
		fixture,

		"maintenance",
		"enable",
		"prod",
		"--wait",
		"--wait-timeout",
		"1s",
		"--poll-interval",
		"5s",
	)
	if code != 3 || report.Assessment == nil || report.Assessment.State != operations.AssessmentInsufficient ||
		report.Submission.Outcome != control.OutcomeAccepted || fixture.patches.Load() != 1 {
		t.Fatalf("denied workloads became verified propagation: code=%d report=%+v", code, report)
	}
}

func TestControlWaitStopsOnReplacementOrTimeout(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		fixture := &controlFixture{replacement: replacement, stalled: !replacement}
		started := time.Now()
		code, report := executeControl(t, fixture, "pause", "prod", "--wait", "--wait-timeout", "1s", "--poll-interval", "5s")
		want := "wait_incomplete"
		if replacement {
			want = "resource_replaced"
		}
		if code != 3 || report.ResultCode != want || fixture.patches.Load() != 1 || time.Since(started) > 3*time.Second {
			t.Fatalf("bounded wait: code=%d report=%+v", code, report)
		}
	}
}

func TestControlFlagsFailBeforeCredentialLoading(t *testing.T) {
	t.Parallel()
	for _, extra := range [][]string{{"--dry-run", "--wait"}, {"--poll-interval", "1ms"}, {"--wait-timeout", "0s"}} {
		args := append([]string{"pause", "prod", "--kubeconfig", "/does/not/exist"}, extra...)
		var stdout, stderr bytes.Buffer
		if code := direct(
			context.Background(),
			args,
			&stdout,
			&stderr,
		); code != 1 || stdout.Len() != 0 ||
			strings.Contains(stderr.String(), "cannot load kubeconfig") {
			t.Fatalf("invalid flags loaded credentials: code=%d stderr=%s", code, &stderr)
		}
	}
}

func TestControlTextAndOutputFailureKeepSubmissionSeparate(t *testing.T) {
	t.Parallel()
	fixture := &controlFixture{}
	server := fixture.server(t, true)
	args := controlArgs(t, statusConfig(t, server.URL), fixture.group, "pause", "prod", "--dry-run")
	var stdout, stderr bytes.Buffer
	if code := direct(context.Background(), args, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "Dry run: the API server would accept spec.paused = true") ||
		!strings.Contains(stdout.String(), "Submission  accepted in dry run, not persisted") {
		t.Fatalf("dry-run text: stdout=%s stderr=%s", &stdout, &stderr)
	}
	if code := direct(context.Background(), args, failingWriter{}, &stderr); code != 1 || fixture.patches.Load() != 2 ||
		strings.Contains(stderr.String(), "observe --request-file") {
		t.Fatal("output failure changed process result or retried the request")
	}
}
