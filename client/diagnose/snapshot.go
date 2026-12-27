package diagnose

import "github.com/kubebao/openbao-operator/client/evidence"

// SnapshotComparison describes the content identity of two reported snapshots.
type SnapshotComparison string

const (
	// SnapshotSame means both digests identify the same snapshot contents.
	SnapshotSame SnapshotComparison = "same"
	// SnapshotDifferent means the digests identify different contents.
	SnapshotDifferent SnapshotComparison = "different"
	// SnapshotUnknown means at least one reported digest is missing or invalid.
	SnapshotUnknown SnapshotComparison = "unknown"
)

// CompareSnapshotDigests compares the latest backup with the snapshot targeted by the
// last completed restore test in the same observation. The result is independent of test outcome.
func CompareSnapshotDigests(latest, tested evidence.Text) SnapshotComparison {
	for _, digest := range []evidence.Text{latest, tested} {
		if digest.State != evidence.ValueReported || digest.Value == nil || !evidence.ValidSnapshotDigest(*digest.Value) {
			return SnapshotUnknown
		}
	}
	if *latest.Value == *tested.Value {
		return SnapshotSame
	}
	return SnapshotDifferent
}
