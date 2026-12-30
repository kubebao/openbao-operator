package membership

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/test/lifecycle/history"
)

func TestCheckRemoval(t *testing.T) {
	one := []string{"bao-0"}
	two := []string{"bao-0", "bao-1"}
	for _, tc := range []struct {
		name string
		from int32
		view RemovalEvidence
		want history.Verdict
	}{
		{"old majority", 3, RemovalEvidence{Voters: two, Healthy: two}, history.Pass},
		{"healthy survivor", 2, RemovalEvidence{Voters: one, Healthy: one}, history.Fail},
		{"acknowledged", 2, RemovalEvidence{Acknowledged: "bao-1"}, history.Pass},
		{"wrong peer", 2, RemovalEvidence{Acknowledged: "bao-0"}, history.Fail},
		{"unhealthy survivor", 3, RemovalEvidence{Voters: two, Healthy: one}, history.Fail},
		{"missing health read", 3, RemovalEvidence{Voters: two}, history.Fail},
		{"incomplete recording", 3, RemovalEvidence{Voters: two, Gap: true}, history.Inconclusive},
		{"victim still present", 3, RemovalEvidence{Voters: []string{"bao-0", "bao-2"}, Healthy: two}, history.Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, CheckRemoval("bao", tc.from, tc.view))
		})
	}
}
