package control

import (
	"bytes"
	"strings"
	"testing"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/operations"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

func TestMaintenanceAcceptanceDoesNotClaimPropagation(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		var out bytes.Buffer
		report := Report{
			ResultCode: "accepted", Submission: &Result{Outcome: OutcomeAccepted},
			Target: evidence.Target{Name: "prod", Namespace: "team"}, Warnings: []string{"maintenance_propagation_blocked_paused"},
		}
		options := Options{Control: operations.ControlMaintenance, Enabled: enabled}
		if err := WriteText(ui.Plain(&out), report, options, TextOptions{}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Maintenance change requested for prod") ||
			!strings.Contains(out.String(), "Reconciliation is paused") || strings.Contains(out.String(), " resume prod") {
			t.Errorf("maintenance result implies propagation or resume: %s", &out)
		}
	}
}

func TestEveryResultCodeHasPlainWording(t *testing.T) {
	t.Parallel()
	target := evidence.Target{Context: "prod-eu", Namespace: "security", Name: "vault", APIGroup: "openbao.org"}
	accepted := &Result{Outcome: OutcomeAccepted}
	for _, tc := range []struct {
		result     string
		submission *Result
		want       string
	}{
		{
			"dry_run_accepted", &Result{Outcome: OutcomeDryRunAccepted},
			"Dry run: the API server would accept spec.paused = true",
		},
		{"accepted", accepted, "Pause requested for vault"},
		{"observed", accepted, "Pause confirmed for vault"},
		{"observation_blocked", accepted, "but not yet applied"},
		{"wait_incomplete", accepted, "Stopped waiting before the operator confirmed the change"},
		{"assessment_incomplete", accepted, "The result could not be assessed"},
		{"unknown", &Result{Outcome: OutcomeUnknown}, "It was not retried."},
		{"denied", &Result{Outcome: OutcomeDenied}, "Pause denied by the API server"},
		{"conflict", &Result{Outcome: OutcomeConflict}, "the cluster changed after it was read"},
		{"invalid", &Result{Outcome: OutcomeInvalid}, "Rejected by the API server as invalid"},
		{"rate_limited", &Result{Outcome: OutcomeRateLimited}, "Rate limited by the API server"},
		{"invalid_control_evidence", nil, "Not submitted: the cluster evidence is not safe to act on"},
		{"not_found", nil, "OpenBaoCluster vault was not found. Nothing was submitted."},
		{"something_new", accepted, "Result: something new"},
	} {
		var buffer bytes.Buffer
		report := Report{Target: target, ResultCode: tc.result, Submission: tc.submission}
		options := Options{Control: operations.ControlPause, Enabled: true}
		if err := WriteText(ui.Plain(&buffer), report, options, TextOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := buffer.String(); !strings.Contains(got, tc.want) ||
			strings.Contains(tc.result, "_") && strings.Contains(got, tc.result) && tc.result != "something_new" {
			t.Fatalf("%s: missing %q or leaked the bare code:\n%s", tc.result, tc.want, got)
		}
	}
}

func TestRestartTextSeparatesMarkerAndRollout(t *testing.T) {
	t.Parallel()
	var buffer bytes.Buffer
	report := Report{
		Target: evidence.Target{
			Namespace: "security",
			Name:      "vault",
			Selection: &evidence.Selection{Context: "prod", Entry: "kubebao"},
		},
		ResultCode: "wait_incomplete",
		Request:    Request{Restart: &operations.RestartPlan{RestartAt: "2026-11-14T12:00:00Z"}},
		Submission: &Result{Outcome: OutcomeAccepted},
		Assessment: &operations.Assessment{
			State:   operations.AssessmentPending,
			Reasons: []operations.AssessmentReason{operations.ReasonRolloutRevision, operations.ReasonRolloutReadiness},
		},
	}
	if err := WriteText(ui.Plain(&buffer), report, Options{Restart: true}, TextOptions{}); err != nil {
		t.Fatal(err)
	}
	got := buffer.String()
	for _, want := range []string{
		"Change             spec.runtime.restartAt = 2026-11-14T12:00:00Z",
		"Observation        pending · the rollout is still replacing Pods; replaced Pods are not Ready yet",
		"Marker configured  unknown",
		"kubebao cluster status vault -n security",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestRejectedControlExplainsAdmissionWithoutInferringCause(t *testing.T) {
	t.Parallel()
	for _, status := range []int{400, 415, 422} {
		var buffer bytes.Buffer
		report := Report{
			Target: evidence.Target{
				Name: "vault", Namespace: "security", APIGroup: "kubebao.org",
				Selection: &evidence.Selection{Context: "east", Entry: "kubebao"},
			},
			ResultCode: "invalid", ExitCode: 1,
			Submission: &Result{Outcome: OutcomeInvalid, StatusCode: status},
		}
		options := Options{Control: operations.ControlPause, Enabled: true}
		if err := WriteText(ui.Plain(&buffer), report, options, TextOptions{}); err != nil {
			t.Fatal(err)
		}
		output := strings.Join(strings.Fields(buffer.String()), " ")
		if !strings.Contains(output, "kubebao cluster status vault -n security --api-group kubebao.org --context east") ||
			strings.Contains(output, "--wait") || strings.Contains(output, "kubebao cluster pause") ||
			strings.Contains(output, "HTTP 422") != (status == 422) {
			t.Fatalf("unsafe or inaccurate rejection guidance: %s", output)
		}
		if status == 422 && (!strings.Contains(output, "validation") || !strings.Contains(output, "concurrent change") ||
			!strings.Contains(output, "existing fields") || !strings.Contains(output, "platform owner")) {
			t.Fatalf("missing admission guidance: %s", output)
		}
	}
}

func TestRestartTextPrioritizesRestrictionsAndPendingPartition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason                  operations.AssessmentReason
		state                   operations.AssessmentState
		result, primary, advice string
	}{
		{
			operations.ReasonRestartStrategy, operations.AssessmentBlocked, "observation_blocked",
			"the StatefulSet update strategy", "OnDelete",
		},
		{
			operations.ReasonRestartPartition, operations.AssessmentPending, "wait_incomplete",
			"the rolling update partition", "Do not submit a new restart",
		},
	} {
		report := Report{
			ReadOnly: true, ResultCode: tc.result, ExitCode: 3,
			Assessment: &operations.Assessment{
				State: tc.state, Reasons: []operations.AssessmentReason{operations.ReasonRestartMarker, tc.reason},
			},
		}
		var buffer bytes.Buffer
		if err := WriteText(ui.Plain(&buffer), report, Options{Restart: true}, TextOptions{}); err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(buffer.String()), " ")
		if !strings.HasPrefix(Reasons(report.Assessment), tc.primary) || !strings.Contains(text, tc.advice) ||
			report.Assessment.Reasons[0] != operations.ReasonRestartMarker {
			t.Fatalf("ranking changed the assessment or obscured the next step: %s", text)
		}
	}
}

func TestRestartGenerationSummaryPreservesConfirmedRestrictions(t *testing.T) {
	t.Parallel()
	a := &operations.Assessment{
		State:   operations.AssessmentInsufficient,
		Reasons: []operations.AssessmentReason{operations.ReasonRestartBlocked, operations.ReasonGeneration},
	}
	report := Report{Assessment: a, Blockers: []operations.RestartBlocker{operations.RestartGenerationUnconfirmed}}
	summary, blockers := report.Summary()
	if got := Reasons(summary); strings.Contains(got, "restriction") || len(blockers) != 0 ||
		len(a.Reasons) != 2 || a.Reasons[0] != operations.ReasonRestartBlocked {
		t.Fatalf("misreported unconfirmed acknowledgement or changed evidence: %q %+v", got, a)
	}
	report.Blockers = append(report.Blockers, operations.RestartPaused)
	summary, blockers = report.Summary()
	if got := Reasons(summary); !strings.Contains(got, "restriction") || len(blockers) != 2 {
		t.Fatalf("generation lag hid pause: %q %+v", got, blockers)
	}
	a.State = operations.AssessmentBlocked
	summary, _ = report.Summary()
	if got := Reasons(summary); !strings.HasPrefix(got, "a restriction blocks the restart") {
		t.Fatalf("lost confirmed restriction: %q", got)
	}
}
