//go:build e2e

package tlskeyexchange

import "testing"

// Go can report a failed subtest after later steps and parent cleanup.
// Defer this in each step so the failure precedes any phase changes.
func reportSubtestFailure(t *testing.T) {
	t.Helper()
	if t.Failed() {
		t.Attr("failure", "subtest")
	}
}
