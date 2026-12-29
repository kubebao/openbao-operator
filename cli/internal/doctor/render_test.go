package doctor

import (
	"bytes"
	"strings"
	"testing"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

func TestConditionFindingsAreTitledByConditionWithATargetedCommand(t *testing.T) {
	t.Parallel()
	target := evidence.Target{
		Selection: &evidence.Selection{Context: "demo"},
		Context:   "demo",
		Namespace: "team-a",
		Name:      "bao",
		UID:       "uid-1",
	}
	ref := evidence.Reference{APIVersion: "kubebao.org/v1alpha1", Kind: "OpenBaoCluster", Namespace: "team-a", Name: "bao", UID: "uid-1"}
	generation, condition := ref, ref
	generation.Field, condition.Field = "metadata.generation", "status.conditions[type=TLSReady]"
	report := Report{
		Complete: true,
		Evidence: evidence.Snapshot{Read: evidence.Read{Target: target, ResultCode: "completed"}, NormalizedEvidence: &diagnose.Capture{}},
		Findings: []Finding{
			{
				RuleID: "KBAO-CONDITION-001", Subsubject: "EtcdEncryptionWarning", Severity: Info, Summary: "OpenBaoCluster team-a/bao",
				Description: "The operator cannot verify encryption.", SuggestedChecks: []string{conditionCheck("EtcdEncryptionWarning")},
			},
			{
				RuleID: "KBAO-CONDITION-001", Subsubject: "TLSReady", Severity: Warning, Summary: "OpenBaoCluster team-a/bao",
				Description: "The operator reports TLSReady=False for the current generation.",
				Evidence:    []evidence.Reference{generation, condition}, SuggestedChecks: []string{conditionCheck("TLSReady")},
			},
		},
		Coverage: []RuleCoverage{{RuleID: "KBAO-CONDITION-001", State: "evaluated"}},
	}
	var buffer bytes.Buffer
	if err := WriteText(ui.Plain(&buffer), report, "findings", TextOptions{}); err != nil {
		t.Fatal(err)
	}
	text := buffer.String()
	for _, want := range []string{
		"! 1 warning, 1 note",
		"! WARNING  Operator conditions: TLSReady  KBAO-CONDITION-001",
		"• INFO  Operator conditions: EtcdEncryptionWarning",
		"→ Show the condition with the operator's message:",
		`kubectl -n team-a get openbaoclusters.kubebao.org bao -o ` + `'jsonpath={.status.conditions[?(@.type=="TLSReady")]}'` +
			` --context demo --kubeconfig FILE`,
		"encrypts Secrets at rest",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Index(text, "TLSReady  KBAO") > strings.Index(text, "EtcdEncryptionWarning") {
		t.Fatalf("warning is not ordered before the note:\n%s", text)
	}
}

func TestIncompleteBeforeNotesAndMissingChildren(t *testing.T) {
	t.Parallel()
	for _, offline := range []bool{false, true} {
		snapshot := evidence.Snapshot{
			Read: evidence.Read{
				Target:     evidence.Target{Name: "prod", UID: "uid-1", Namespace: "team"},
				ResultCode: "incomplete",
				Collection: []evidence.Step{{Action: "list", Resource: "statefulsets", Outcome: "denied"}},
			},
			NormalizedEvidence: &diagnose.Capture{Clusters: []diagnose.ClusterInput{{}}},
			Associations:       []shared.Association{},
		}
		report := Report{
			Evidence: snapshot, Findings: []Finding{{Severity: Info, Description: "An advisory."}},
			Coverage: []RuleCoverage{{State: "insufficient_evidence", RuleID: "KBAO-POD-001"}},
		}
		var out bytes.Buffer
		if err := WriteText(ui.Plain(&out), report, "incomplete", TextOptions{Offline: offline}); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		first := strings.Index(text, "? Diagnosis incomplete")
		if first != 0 || !strings.Contains(text, "1 note") || strings.Contains(text, "✓") {
			t.Fatal(text)
		}
		if !strings.Contains(text, "Kubernetes denied list access to statefulsets") ||
			strings.Contains(text, "no owned") || !strings.Contains(text, "statefulsets · permission denied") {
			t.Fatal(text)
		}
		snapshot.Collection[0].Outcome = "collected"
		snapshot.ResultCode = "completed"
		if !strings.Contains(ownershipTree(snapshot, false), "no owned") {
			t.Fatal("lost complete empty collection")
		}
	}
}
