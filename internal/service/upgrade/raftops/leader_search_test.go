package raftops

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScanOnlyAcceptedVoters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, revision string
		replicas       int32
		pods           []string
	}{
		{"original", "", 3, []string{"vault-0", "vault-1", "vault-2"}},
		{"promoted", "rev", 5, []string{"vault-rev-0", "vault-rev-1", "vault-rev-2", "vault-rev-3", "vault-rev-4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "ns", VoterRevision: tc.revision, ClusterReplicas: tc.replicas}
			var visited []string
			url := cfg.scanLeader(t.Context(), func(_ context.Context, url string) (bool, error) {
				visited = append(visited, url)
				if len(visited) == 1 {
					return true, errors.New("leadership read interrupted")
				}
				return len(visited) == len(tc.pods), nil
			})
			require.Len(t, visited, len(tc.pods))
			for i, pod := range tc.pods {
				require.Equal(t, "https://"+pod+".vault.ns.svc:8200", visited[i])
			}
			require.Equal(t, visited[len(tc.pods)-1], url)
		})
	}
}

func TestLeaderSearchWaitBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "ns", ClusterReplicas: 2, VoterRevision: "rev"}
		probes := 0
		absent := func(_ context.Context, url string) (bool, error) {
			require.Equal(t, []string{firstVoter, nextVoter}[probes%2], url)
			probes++
			return false, nil
		}
		start := time.Now()
		url, err := cfg.findLeader(t.Context(), absent)
		require.Empty(t, url)
		require.ErrorContains(t, err, "no leader found among 2 pods")
		require.Equal(t, 20, probes)
		require.Equal(t, 20*time.Second, time.Since(start), "ten scans include the delay after the last miss")

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = cfg.findLeader(ctx, absent)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 22, probes)
		canceled, stop := context.WithCancel(t.Context())
		stop()
		_, err = cfg.findLeader(canceled, absent)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 22, probes)
		require.Equal(t, 21*time.Second, time.Since(start))
	})
}

func TestWaitForNewLeader(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		changedAt, timeout, elapsed time.Duration
		first, want                 string
	}{
		{"poll after same leader", 500 * time.Millisecond, 0, 500 * time.Millisecond, firstVoter, nextVoter},
		{"same leader rechecked after election", time.Minute, 0, 5 * time.Second, firstVoter, firstVoter},
		{"search resumes on same pool after timeout", 7 * time.Second, 0, 7 * time.Second, "", nextVoter},
		{"caller timeout wins over an earlier observation", time.Minute, 750 * time.Millisecond, 750 * time.Millisecond, firstVoter, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "ns", ClusterReplicas: 2, VoterRevision: "rev"}
				ctx := t.Context()
				if tc.timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				start := time.Now()
				url, err := cfg.waitForNewLeader(ctx, firstVoter, func(_ context.Context, url string) (bool, error) {
					require.Contains(t, []string{firstVoter, nextVoter}, url)
					if time.Since(start) >= tc.changedAt {
						return url == nextVoter, nil
					}
					return url == tc.first, nil
				})
				if tc.timeout > 0 {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.want, url)
				require.Equal(t, tc.elapsed, time.Since(start))
			})
		})
	}
}
