package evidence

import (
	"time"

	"github.com/kubebao/openbao-operator/client/diagnose"
	shared "github.com/kubebao/openbao-operator/client/evidence"
)

// RestoreTestSummary describes a completed result separately from an active reservation.
type RestoreTestSummary struct {
	LastOutcome        string                      `json:"lastOutcome"`
	FinishedAt         *time.Time                  `json:"finishedAt"`
	Active             *bool                       `json:"active"`
	SnapshotComparison diagnose.SnapshotComparison `json:"snapshotComparison"`
}

// SummarizeRestoreTest derives the display fields from one cluster observation.
func SummarizeRestoreTest(backup shared.Backup) *RestoreTestSummary {
	if backup.State != shared.ObjectReported {
		return nil
	}
	test := backup.RestoreTest
	result := &RestoreTestSummary{LastOutcome: "unknown", SnapshotComparison: diagnose.SnapshotUnknown}
	if test.State != shared.ObjectReported {
		return result
	}
	switch test.Active {
	case shared.ObjectReported:
		result.Active = new(true)
	case shared.ObjectAbsent, shared.ObjectNull:
		result.Active = new(false)
	}
	switch test.Last {
	case shared.ObjectAbsent, shared.ObjectNull:
		result.LastOutcome = "none"
	case shared.ObjectReported:
		result.SnapshotComparison = diagnose.CompareSnapshotDigests(backup.SnapshotDigest, test.SnapshotDigest)
		result.FinishedAt = test.FinishedAt.Value
		if test.LastOutcome.State == shared.ValueReported && test.LastOutcome.Value != nil {
			switch *test.LastOutcome.Value {
			case "Passed":
				result.LastOutcome = "passed"
			case "Failed":
				result.LastOutcome = "failed"
			}
		}
	}
	return result
}
