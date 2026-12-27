package status

import (
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

func TestListShowsBackupAgeAndControlCoverage(t *testing.T) {
	t.Parallel()
	paused := true
	const uid = "12345678-9999-9999-9999-1234567890ab"
	view := ListView{
		Target:     evidence.Target{Context: "fixture", Namespace: "team", APIGroup: "kubebao.org"},
		ResultCode: "completed", CompletedAt: time.Date(2026, 1, 1, 11, 45, 0, 0, time.UTC),
		Rows: []ListRow{{Namespace: "team", Name: "prod", UID: uid, Observation: &evidence.Observation{
			Paused: &paused, ObservedVersion: "2.6.4", Backup: &evidence.Backup{LastBackupTime: "2026-01-01T10:15:00Z"},
		}}},
	}
	for _, width := range []int{80, 120} {
		view.Width = width
		var b strings.Builder
		if err := WriteList(&b, view); err != nil {
			t.Fatal(err)
		}
		text := b.String()
		if !strings.Contains(text, "LAST BACKUP") || !strings.Contains(text, "1h 30m ago") ||
			strings.Contains(text, uid) || !strings.Contains(text, "kubebao.org") ||
			strings.Contains(text, "paused, ?") != (width == 80) {
			t.Fatalf("width %d: %s", width, text)
		}
	}
	view.Width, view.Verbose = 80, true
	view.Rows[0].Name = "a-cluster-name-too-long-for-a-table-with-a-uid"
	view.Rows[0].Observation.Backup.LastBackupTime = "2026-01-01T12:15:00Z"
	var b strings.Builder
	if err := WriteList(&b, view); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), uid) || !strings.Contains(b.String(), view.Rows[0].Name) ||
		strings.Contains(b.String(), "ago") || !strings.Contains(b.String(), "unknown") {
		t.Fatal(b.String())
	}
}
