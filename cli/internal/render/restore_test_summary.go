package render

import (
	"time"

	ui "github.com/kubebao/openbao-operator-cli/clikit/terminal"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// RestoreTestFields renders the same reported facts for live and archived observations.
func RestoreTestFields(test *evidence.RestoreTestSummary) []ui.Field {
	if test == nil {
		return nil
	}
	active := "unknown"
	if test.Active != nil {
		active = "no"
		if *test.Active {
			active = "yes"
		}
	}
	fields := []ui.Field{
		{Label: "Last completed restore test", Value: test.LastOutcome},
	}
	if test.FinishedAt != nil {
		fields = append(fields, ui.Field{Label: "Test finished", Value: test.FinishedAt.UTC().Format(time.RFC3339Nano)})
	}
	return append(fields,
		ui.Field{Label: "Test snapshot vs latest backup", Value: string(test.SnapshotComparison)},
		ui.Field{Label: "Active test reservation", Value: active},
	)
}
