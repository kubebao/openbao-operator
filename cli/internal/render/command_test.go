package render

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

func TestClusterCommandUsesLiteralContextAndBoundSelection(t *testing.T) {
	t.Parallel()
	target := evidence.Target{Namespace: "platform", APIGroup: "kubebao.org", Context: "display", Selection: &evidence.Selection{
		Entry: "kubectl", Target: "prod", Context: "prod west's cluster $(uname)",
	}}
	got := ClusterCommand(target, "check", "app", "--require", "available")
	want := `kubectl kubebao --target prod cluster check app --require available -n platform --api-group kubebao.org ` +
		`--context 'prod west'"'"'s cluster $(uname)' --kubeconfig FILE`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	target.Selection.Entry = "kubectl-portable"
	portable := ClusterCommand(target, "check", "app", "--require", "available")
	if expected := strings.Replace(want, " --target ", " --portable --target ", 1); portable != expected {
		t.Fatalf("got %q, want %q", portable, expected)
	}
	const bundle = "kubectl kubebao --portable cluster doctor --bundle support.tar"
	if got := FileCommand(target.Selection.Entry, "doctor", "--bundle", "support.tar"); got != bundle {
		t.Fatal(got)
	}
	if c := ClusterCommand(target, "list"); c != "" {
		t.Errorf("suggested a conflicting selection %q", c)
	}
	data, err := json.Marshal(target)
	if err != nil || strings.Contains(string(data), "prod west") || strings.Contains(string(data), "prod") {
		t.Fatalf("local selection in JSON: %s (%v)", data, err)
	}
	for _, name := range []string{"", "prod\nwest", "Bearer PRIVATE_CANARY", "token=PRIVATE_CANARY"} {
		target.Selection.Context = name
		if c := ClusterCommand(target, "status", "app"); c != "" {
			t.Error("suggested a command with an unsafe context")
		}
	}
}
