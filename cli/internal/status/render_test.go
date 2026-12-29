package status

import (
	"bytes"
	"strings"
	"testing"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

func reported(value string) shared.Text {
	return shared.Text{State: shared.ValueReported, Value: &value}
}

func count(value int64) shared.Integer {
	return shared.Integer{State: shared.ValueReported, Value: &value}
}

func flag(value bool) shared.Boolean {
	return shared.Boolean{State: shared.ValueReported, Value: &value}
}

func moment(value string) shared.Timestamp {
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return shared.Timestamp{State: shared.ValueReported, Value: &at}
}

func snapshot() View {
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	return View{
		Read: evidence.Read{
			ResultCode:  "completed",
			CompletedAt: at,
			Target: evidence.Target{
				Selection:  &evidence.Selection{Context: "prod-eu"},
				Context:    "prod-eu",
				Namespace:  "security",
				Name:       "vault",
				APIVersion: "openbao.org/v1alpha1",
			},
		},
		Observation: &evidence.Observation{Available: shared.ConditionTrue, Cluster: &shared.Cluster{
			Reference:  shared.Reference{CollectedAt: shared.Timestamp{State: shared.ValueReported, Value: &at}},
			Generation: count(4), ObservedGeneration: count(4), DesiredVersion: reported("2.6.4"), ObservedVersion: reported("2.6.4"),
			DesiredReplicas: count(3), ReadyReplicas: count(3),
			Conditions: shared.Conditions{State: shared.ValueReported, Values: []shared.Condition{{
				Type: "Available", Status: shared.ConditionTrue, Reason: reported("AllReplicasReady"), ObservedGeneration: count(4),
			}}},
			Paused: flag(false), Maintenance: shared.Maintenance{State: shared.ObjectReported, Enabled: flag(false)},
			Backup: shared.Backup{
				State: shared.ObjectReported, LastSuccessAt: moment("2026-11-14T09:30:00Z"), ConsecutiveFailures: count(0),
			},
		}},
	}
}

func text(t *testing.T, report View, options TextOptions) string {
	t.Helper()
	var buffer bytes.Buffer
	if err := WriteText(ui.Plain(&buffer), report, options); err != nil {
		t.Fatal(err)
	}
	return buffer.String()
}

func TestQuietClusterShowsOnlyReportedFacts(t *testing.T) {
	t.Parallel()
	got := squeeze(text(t, snapshot(), TextOptions{}))
	for _, want := range []string{
		"OpenBaoCluster vault namespace security · context prod-eu",
		"✓ Available for the observed generation", "Voter template unconfirmed",
		"Voters 3 of 3 ready",
		"Last backup 2026-11-14T09:30:00Z (2h 30m ago)",
		"Reconciliation active",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	for _, hidden := range []string{"Read replicas", "Restore hold", "Operation lock", "Break glass", "Interpretation limits", "\x1b["} {
		if strings.Contains(got, hidden) {
			t.Fatalf("default view shows %q:\n%s", hidden, got)
		}
	}
	verbose := squeeze(text(t, snapshot(), TextOptions{Verbose: true}))
	for _, want := range []string{"Read replicas", "Restore hold not reported", "Operation lock not reported", "Interpretation limits"} {
		if !strings.Contains(verbose, want) {
			t.Fatalf("verbose view omits %q:\n%s", want, verbose)
		}
	}
}

func TestAttentionAndRestrictionsAreProminent(t *testing.T) {
	t.Parallel()
	report := snapshot()
	report.Observation.Attention = []evidence.Attention{
		{Rule: diagnose.RuleRestriction, Severity: diagnose.SeverityWarning, Summary: "Reconciliation is paused."},
	}
	report.Observation.Missing = []diagnose.RuleID{diagnose.RuleSealed}
	o := report.Observation.Cluster
	o.Paused, o.RestoreHold = flag(true), reported("restore-1")
	o.ObservedVersion, o.ReadyReplicas = reported("2.6.3"), count(2)
	o.Backup.ConsecutiveFailures, o.Backup.LastFailureReason = count(3), reported("UploadFailed")
	got := squeeze(text(t, report, TextOptions{}))
	for _, want := range []string{
		"! Needs attention",
		"! Reconciliation is paused.",
		"? Unconfirmed checks · Sealed state",
		"kubebao-cluster doctor vault -n security --context prod-eu",
		"installed 2.6.3 · requested 2.6.4",
		"2 of 3 ready",
		"Reconciliation paused",
		"Restore hold restore-1",
		"3 consecutive failures · UploadFailed",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestRejectedEvidenceReplacesTheVerdict(t *testing.T) {
	t.Parallel()
	got := text(t, snapshot(), TextOptions{ValidationPath: "clusters[0].observation.generation"})
	if !strings.Contains(got, "✗ Reported fields cannot be interpreted") || !strings.Contains(got, "clusters[0].observation.generation") ||
		strings.Contains(got, "Available for the observed") || strings.Contains(got, "Last backup") {
		t.Fatalf("rejected evidence:\n%s", got)
	}
	missing := View{Read: evidence.Read{ResultCode: "resource_replaced", Target: evidence.Target{Namespace: "security", Name: "vault"}}}
	if got := text(t, missing, TextOptions{}); !strings.Contains(got, "The cluster was replaced by a resource with a different UID.") {
		t.Fatalf("unavailable status:\n%s", got)
	}
}

// squeeze collapses column padding so assertions do not depend on label widths.
func squeeze(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

func TestAvailableVotersWithPendingTemplateAndRetry(t *testing.T) {
	t.Parallel()
	report := snapshot()
	report.Observation.VoterTemplateCurrent = shared.ConditionFalse
	c := report.Observation.Cluster
	c.Voters = &shared.ActiveVoters{
		UpdatedReplicas: count(0), SealedReplicas: count(0),
		Version: reported("2.6.3"), ReportedLeader: reported("vault-1"),
	}
	c.ActiveUpgrade = &shared.UpgradeRecord{
		State: shared.ObjectReported, ExecutionID: "exec-2", Strategy: "RollingUpdate",
		FromVersion: "2.6.3", TargetVersion: "2.6.4", Stage: "UpdatingVoters",
	}
	c.LastUpgrade = &shared.UpgradeRecord{
		State: shared.ObjectReported, ExecutionID: "exec-1", Strategy: "RollingUpdate",
		FromVersion: "2.6.3", TargetVersion: "2.6.4", Outcome: "Failed",
	}
	got := squeeze(text(t, report, TextOptions{}))
	more := squeeze(text(t, report, TextOptions{Verbose: true}))
	for _, want := range []string{
		"Voter template pending", "Voter version 2.6.3", "Updated voters 0", "Available True",
		"Active upgrade 2.6.3 → 2.6.4 · UpdatingVoters", "Last upgrade 2.6.3 → 2.6.4 · Failed",
	} {
		if !strings.Contains(got, want) || !strings.Contains(more, want) {
			t.Fatalf("missing %q in %s or %s", want, got, more)
		}
	}
	for _, detail := range []string{"Reported leader vault-1", "Sealed voters 0", "exec-1", "exec-2"} {
		if strings.Contains(got, detail) || !strings.Contains(more, detail) {
			t.Fatalf("expected %q only with --verbose: %s vs %s", detail, got, more)
		}
	}
}
