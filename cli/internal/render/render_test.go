package render

import (
	"bytes"
	"testing"
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"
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
	for value, want := range map[string]string{
		"2026-11-14T11:59:15Z": "45s ago",
		"2026-11-14T09:30:00Z": "2h 30m ago",
		"2026-11-12T08:00:00Z": "2d 4h ago",
		"2026-11-15T00:00:00Z": "",
		"yesterday":            "",
	} {
		if got := Since(value, reference); got != want {
			t.Fatalf("Since(%q) = %q, want %q", value, got, want)
		}
	}
	if Timestamp("", reference) != "not reported" {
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
