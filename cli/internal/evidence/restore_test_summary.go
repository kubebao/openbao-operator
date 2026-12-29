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
	return &RestoreTestSummary{
		LastOutcome: test.Result(), FinishedAt: test.FinishedAt.Value, Active: test.Active.Present(),
		SnapshotComparison: diagnose.CompareSnapshotDigests(backup.SnapshotDigest, test.SnapshotDigest),
	}
}
