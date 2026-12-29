package diagnose_test

import (
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/client/diagnose"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func TestCompareSnapshotDigests(t *testing.T) {
	t.Parallel()
	a := text("sha256:" + strings.Repeat("a", 64))
	b := text("sha256:" + strings.Repeat("b", 64))
	if got := diagnose.CompareSnapshotDigests(a, a); got != diagnose.SnapshotSame {
		t.Errorf("equal digests: %s", got)
	}
	if got := diagnose.CompareSnapshotDigests(a, b); got != diagnose.SnapshotDifferent {
		t.Errorf("distinct digests: %s", got)
	}
	for _, bad := range []evidence.Text{
		{},
		{State: evidence.ValueReported},
		{State: evidence.ValueUnknown},
		{State: evidence.ValueInvalid},
		{State: evidence.ValueImplied, Value: a.Value},
		text("sha256:" + strings.Repeat("A", 64)), text("sha256:abc"), text("md5:invalid"),
	} {
		for _, pair := range [][2]evidence.Text{{a, bad}, {bad, a}, {bad, bad}} {
			if got := diagnose.CompareSnapshotDigests(pair[0], pair[1]); got != diagnose.SnapshotUnknown {
				t.Errorf("unusable digest with state %q: %s", bad.State, got)
			}
		}
	}
}
