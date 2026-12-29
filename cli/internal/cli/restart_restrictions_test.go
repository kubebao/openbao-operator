package cli

import (
	"bytes"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/client/operations"

	"github.com/kubebao/openbao-operator/cli/internal/control"
)

func restrictedCluster(blocker operations.RestartBlocker) map[string]any {
	cluster := (&restartFixture{group: "openbao.org", generation: 2}).cluster()
	metadata := cluster["metadata"].(map[string]any)
	status, spec := cluster["status"].(map[string]any), cluster["spec"].(map[string]any)
	switch blocker {
	case operations.RestartPauseUnknown:
		spec["paused"] = "invalid"
	case operations.RestartBlueGreen:
		status["blueGreen"] = map[string]any{"phase": "Idle"}
	case operations.RestartBlueGreenUnknown:
		status["blueGreen"] = "invalid"
	case operations.RestartOperationLockUnknown:
		status["operationLock"] = "invalid"
	case operations.RestartRestoreHoldUnknown:
		metadata["annotations"] = map[string]any{"openbao.org/restore-hold": false}
	case operations.RestartPaused:
		spec["paused"] = true
	case operations.RestartOperationLock:
		status["operationLock"] = map[string]any{"operation": "Restore"}
	case operations.RestartRestoreHold:
		metadata["annotations"] = map[string]any{"openbao.org/restore-hold": "restore-1"}
	case operations.RestartBreakGlass:
		status["breakGlass"] = map[string]any{"active": true}
	case operations.RestartBreakGlassUnknown:
		status["breakGlass"] = map[string]any{}
	case operations.RestartRequestedStrategy:
		spec["upgrade"] = map[string]any{"strategy": "BlueGreen"}
	case operations.RestartEffectiveStrategy:
		status["acceptedUpgradeStrategy"] = "BlueGreen"
	case operations.RestartStrategyUnknown:
		delete(spec, "upgrade")
	case operations.RestartGenerationUnconfirmed:
		status["observedGeneration"] = 1
	}

	return cluster
}

func TestRestartRestrictionsDoNotSubmit(t *testing.T) {
	t.Parallel()
	for _, blocker := range []operations.RestartBlocker{
		operations.RestartPaused, operations.RestartOperationLock, operations.RestartRestoreHold,
		operations.RestartBreakGlass, operations.RestartBreakGlassUnknown, operations.RestartRequestedStrategy,
		operations.RestartEffectiveStrategy, operations.RestartStrategyUnknown, operations.RestartGenerationUnconfirmed,
		operations.RestartPauseUnknown, operations.RestartBlueGreen, operations.RestartBlueGreenUnknown,
		operations.RestartOperationLockUnknown, operations.RestartRestoreHoldUnknown,
	} {
		t.Run(string(blocker), func(t *testing.T) {
			cluster := restrictedCluster(blocker)
			server := statusServer(t, "context-namespace", func(w http.ResponseWriter, _ *http.Request) { restartJSON(t, w, cluster) })
			cfg := statusConfig(t, server.URL)
			run := func(verb string, code int, flags ...string) string {
				t.Helper()
				var stdout, stderr bytes.Buffer
				inv := targetInvocation("kubectl", "openbao.org")
				inv.Target.Binding = bytes.Replace(inv.Target.Binding, []byte("alternate"), []byte("fixture"), 1)
				args := []string{verb, "prod", "--kubeconfig", cfg}
				if verb == "restart" && !slices.Contains(flags, "--dry-run") {
					args = append(args, "--submit", "--request-file", filepath.Join(t.TempDir(), "request.json"))
				}
				if got := Execute(t.Context(), inv, append(args, flags...), &stdout, &stderr); got != code {
					t.Fatalf("exit %d: %s %s", got, &stdout, &stderr)
				}
				return stdout.String()
			}
			raw := run("restart", 3, "-o", "json")
			report := decodeReport[struct {
				control.RestartReport
				resultInfo
			}](t, raw, "cluster restart", 3)
			if report.Submission != nil || report.Plan != nil || !slices.Contains(report.Blockers, blocker) ||
				report.ResultCode != "restart_blocked" || report.Reason != string(blocker) || report.Strategy == nil {
				t.Fatalf("blocked restart was not explained: %s", raw)
			}
			output := squeezeText(run("restart", 3, "--dry-run"))
			if !strings.Contains(output, blocker.Summary()) || !strings.Contains(output,
				"kubectl kubebao --target payments-prod cluster status prod -n context-namespace --api-group openbao.org") ||
				strings.Contains(output, "kubectl kubebao --target payments-prod cluster restart") {
				t.Fatalf("unsafe or missing restart guidance: %s", output)
			}
			if blocker == operations.RestartStrategyUnknown {
				assertMissingRequestedStrategy(t, output, squeezeText(run("status", 0, "-v")))
			}
		})
	}
}

func assertMissingRequestedStrategy(t *testing.T, output, status string) {
	t.Helper()
	for _, text := range []string{output, status} {
		if !strings.Contains(text, "Requested strategy not reported") ||
			!strings.Contains(text, "Accepted strategy RollingUpdate") {
			t.Fatalf("absent strategy inferred from accepted default: %s", text)
		}
	}
}

func TestAcceptedRestartAwaitingGenerationAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			f := &restartFixture{workload: "generation-lag"}
			server := f.server(t, true)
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
				"-o",
				format,
			)
			var out, stderr bytes.Buffer
			if code := direct(t.Context(), args, &out, &stderr); code != 3 || f.patches.Load() != 1 {
				t.Fatalf("wanted one submission and an incomplete wait: %d %s %s", code, &out, &stderr)
			}
			if format == "text" {
				text := squeezeText(out.String())
				if !strings.Contains(text, "accepted by the API server") || !strings.Contains(text, "current cluster generation") ||
					strings.Contains(text, "restriction blocks") || strings.Contains(text, "Restart not submitted") {
					t.Fatalf("missing acknowledgement misreported as a restriction: %s", text)
				}
				return
			}
			report := decodeReport[struct {
				control.RestartReport
				resultInfo
			}](t, out.String(), "cluster restart", 3)
			want := []operations.AssessmentReason{operations.ReasonGeneration, operations.ReasonRestartBlocked}
			if report.Submission == nil || report.Submission.Outcome != control.OutcomeAccepted ||
				report.ResultCode != "wait_incomplete" || report.Assessment == nil ||
				report.Assessment.State != operations.AssessmentInsufficient || !slices.Equal(report.Assessment.Reasons, want) ||
				report.Reason != string(operations.ReasonGeneration) || len(report.Blockers) != 0 {
				t.Fatalf("missing acknowledgement obscured or changed evidence: %s", &out)
			}
		})
	}
}

func TestRestartGenerationLagKeepsIndependentRestrictions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		workload            string
		blocker             operations.RestartBlocker
		requested, accepted string
	}{
		{"generation-lag-paused", operations.RestartPaused, "RollingUpdate", "RollingUpdate"},
		{"generation-lag-requested", operations.RestartRequestedStrategy, "BlueGreen", "RollingUpdate"},
		{"generation-lag-accepted", operations.RestartEffectiveStrategy, "RollingUpdate", "BlueGreen"},
	} {
		t.Run(tc.workload, func(t *testing.T) {
			t.Parallel()
			f := &restartFixture{workload: tc.workload}
			cfg := statusConfig(t, f.server(t, true).URL)
			file := filepath.Join(t.TempDir(), "request.json")
			args := []string{
				"restart", "prod", "--kubeconfig", cfg, "--context", "fixture", "-n", "context-namespace", "--api-group", f.group,
				"--submit", "--request-file", file, "--wait", "--wait-timeout", "1s", "--poll-interval", "5s", "-o", "json",
			}
			var out, diag bytes.Buffer
			if code := direct(t.Context(), args, &out, &diag); code != 3 || f.patches.Load() != 1 {
				t.Fatalf("expected one submission and incomplete evidence: %d %s %s", code, &out, &diag)
			}
			got := decodeReport[struct {
				control.RestartReport
				resultInfo
			}](t, out.String(), "cluster restart", 3)
			want := []operations.AssessmentReason{operations.ReasonGeneration, operations.ReasonRestartBlocked}
			if got.Submission == nil || got.Submission.Outcome != control.OutcomeAccepted || got.Assessment == nil ||
				got.Assessment.State != operations.AssessmentInsufficient || !slices.Equal(got.Assessment.Reasons, want) ||
				!slices.Contains(got.MissingEvidence, string(operations.ReasonRestartBlocked)) ||
				!slices.Contains(got.Blockers, tc.blocker) || !slices.Contains(got.Blockers, operations.RestartGenerationUnconfirmed) ||
				got.Strategy == nil || got.Strategy.Requested.Value == nil || *got.Strategy.Requested.Value != tc.requested ||
				got.Strategy.Accepted.Value == nil || *got.Strategy.Accepted.Value != tc.accepted {
				t.Fatalf("generation lag hid restart restrictions: %s", &out)
			}
			out.Reset()
			diag.Reset()
			observe := []string{"observe", "--request-file", file, "--kubeconfig", cfg, "--context", "fixture"}
			code := direct(t.Context(), observe, &out, &diag)
			text := squeezeText(out.String())
			if code != 3 || f.patches.Load() != 1 || !strings.Contains(text, tc.blocker.Summary()) ||
				!strings.Contains(text, "a restriction blocks the restart") || !strings.Contains(text, "current cluster generation") ||
				!strings.Contains(text, "Requested strategy "+tc.requested) || !strings.Contains(text, "Accepted strategy "+tc.accepted) {
				t.Fatalf("read-only check lost restart evidence: %d %s %s", code, text, &diag)
			}
		})
	}
}
