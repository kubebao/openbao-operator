package render

import (
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// RestoreTestFields renders the same reported facts for live and archived observations.
func RestoreTestFields(test *evidence.RestoreTestSummary) []Field {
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
	fields := []Field{
		{Label: "Last completed restore test", Value: test.LastOutcome},
	}
	if test.FinishedAt != nil {
		fields = append(fields, Field{Label: "Test finished", Value: test.FinishedAt.UTC().Format(time.RFC3339Nano)})
	}
	return append(fields,
		Field{Label: "Test snapshot vs latest backup", Value: string(test.SnapshotComparison)},
		Field{Label: "Active test reservation", Value: active},
	)
}
