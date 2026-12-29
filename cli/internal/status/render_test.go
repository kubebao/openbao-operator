package status

import (
	"bytes"
	"strings"
	"testing"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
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

func snapshot() evidence.Snapshot {
	at := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	return evidence.Snapshot{
		ResultCode:  "completed",
		CompletedAt: at,
		Target: evidence.Target{
			Selection:  &evidence.Selection{Context: "prod-eu"},
			Context:    "prod-eu",
			Namespace:  "security",
			Name:       "vault",
			APIVersion: "openbao.org/v1alpha1",
		},
		Observation: &evidence.Observation{Cluster: &shared.Cluster{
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

func text(t *testing.T, report evidence.Snapshot, options TextOptions) string {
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
		"✓ No issues reported by the operator",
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
		{Code: "KBAO-RESTRICTION-001", Summary: "Reconciliation is paused."},
		{Code: "KBAO-CLUSTER-002_incomplete", Summary: "ignored in text"},
	}
	o := report.Observation.Cluster
	o.Paused, o.RestoreHold = flag(true), reported("restore-1")
	o.ObservedVersion, o.ReadyReplicas = reported("2.6.3"), count(2)
	o.Backup.ConsecutiveFailures, o.Backup.LastFailureReason = count(3), reported("UploadFailed")
	got := squeeze(text(t, report, TextOptions{}))
	for _, want := range []string{
		"! Needs attention",
		"! Reconciliation is paused.",
		"? Sealed state: not enough evidence to evaluate KBAO-CLUSTER-002",
		"kubebao-cluster doctor vault -n security --context prod-eu",
		"2.6.3 running · 2.6.4 desired",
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
		strings.Contains(got, "No issues reported") {
		t.Fatalf("rejected evidence:\n%s", got)
	}
	missing := evidence.Snapshot{ResultCode: "resource_replaced", Target: evidence.Target{Namespace: "security", Name: "vault"}}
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
