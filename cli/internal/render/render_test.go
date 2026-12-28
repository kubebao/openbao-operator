package render

import (
	"bytes"
	"testing"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	shared "github.com/kubebao/openbao-operator/client/evidence"
)

func TestLayoutAlignsStyledText(t *testing.T) {
	t.Parallel()
	var buffer bytes.Buffer
	text := ui.Fields([]ui.Field{{Label: "Voters", Value: ui.Paint(ui.Good, "3 of 3 ready")}, {Label: "Maintenance", Value: "off"}}, "  ") +
		ui.Table([]string{"RULE", "RESULT"}, [][]string{{ui.Paint(ui.Bad, "KBAO-POD-001"), "evaluated"}, {"KBAO-X", "excluded"}}, "  ") +
		Tree(Node{Label: "OpenBaoCluster prod", Children: []Node{
			{Label: "StatefulSet prod", Children: []Node{{Label: "Pod prod-0"}, {Label: "Pod prod-1"}}},
			{Label: "OpenBaoRestore nightly"},
		}}, "")
	if _, err := ui.Plain(&buffer).WriteString(text); err != nil {
		t.Fatal(err)
	}
	want := `  Voters       3 of 3 ready
  Maintenance  off
  RULE          RESULT
  KBAO-POD-001  evaluated
  KBAO-X        excluded
OpenBaoCluster prod
├── StatefulSet prod
│   ├── Pod prod-0
│   ╰── Pod prod-1
╰── OpenBaoRestore nightly
`
	if buffer.String() != want {
		t.Fatalf("layout mismatch:\n%s\nwant:\n%s", buffer.String(), want)
	}
}

func TestTimes(t *testing.T) {
	t.Parallel()
	reference := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	for age, want := range map[time.Duration]string{
		45 * time.Second:             "45s ago",
		2*time.Hour + 30*time.Minute: "2h 30m ago",
		52 * time.Hour:               "2d 4h ago",
		-12 * time.Hour:              "",
	} {
		at := reference.Add(-age)
		if got := Since(shared.Timestamp{State: shared.ValueReported, Value: &at}, reference); got != want {
			t.Fatalf("Since(%s) = %q, want %q", at, got, want)
		}
	}
	missing := shared.Timestamp{State: shared.ValueUnknown}
	if Since(missing, reference) != "" || Timestamp(missing, reference) != "not reported" {
		t.Fatal("missing timestamp is not reported")
	}
}

func TestVocabularyKeepsUnknownCodesReadable(t *testing.T) {
	t.Parallel()
	if TargetResult("brand_new_code") != "returned brand new code" || CollectionOutcome("odd_case") != "odd case" {
		t.Fatal("unknown codes must remain visible")
	}
	if Resource("", "pods") != "pods" || Resource("apps", "statefulsets") != "statefulsets.apps" {
		t.Fatal("resource names")
	}
}
