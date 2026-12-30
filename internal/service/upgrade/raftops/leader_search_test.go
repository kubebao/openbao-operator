package raftops

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSearchRevisionUsesAcceptedPopulation(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "ns", ClusterReplicas: 2, BlueReplicas: 4, GreenRevision: testGreenRevision}
	for _, tc := range []struct {
		name, revision    string
		attempts, foundAt int
		pods              []string
	}{
		{name: "unrevisioned Blue includes its last voter", foundAt: 4, pods: []string{"vault-0", "vault-1", "vault-2", "vault-3"}},
		{name: "stop at the first leader", foundAt: 2, pods: []string{"vault-0", "vault-1"}},
		{name: "only Green retries from ordinal zero", revision: testGreenRevision, attempts: 2, foundAt: 3,
			pods: []string{"vault-green-0", "vault-green-1", "vault-green-0"}},
		{name: "one unsuccessful Green scan", revision: testGreenRevision, attempts: 1, pods: []string{"vault-green-0", "vault-green-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visited []string
			url, err := searchRevision(t.Context(), cfg, tc.revision, RetryPolicy{MaxAttempts: tc.attempts},
				func(_ context.Context, url string) bool {
					visited = append(visited, url)
					return len(visited) == tc.foundAt
				})
			require.Len(t, visited, len(tc.pods))
			for i, pod := range tc.pods {
				require.Equal(t, "https://"+pod+".vault.ns.svc:8200", visited[i])
			}
			if tc.foundAt == 0 {
				require.Empty(t, url)
				require.Equal(t, ReasonPrimaryLeaderNotFound, ReasonCodeFromError(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, visited[tc.foundAt-1], url)
		})
	}
}

func TestLeaderSearchWaitBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// With no addresses to probe, only the search timers can advance time.
		cfg := &ExecutorConfig{}
		start := time.Now()
		url, found := FindLeaderOnce(t.Context(), cfg, "")
		require.Empty(t, url)
		require.False(t, found)
		require.Zero(t, time.Since(start))

		_, err := FindLeader(t.Context(), cfg, "")
		require.Equal(t, ReasonPrimaryLeaderNotFound, ReasonCodeFromError(err))
		require.Equal(t, 20*time.Second, time.Since(start), "ten scans include the delay after the last miss")

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = FindLeader(ctx, cfg, "")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, ReasonDeadlineExceeded, ReasonCodeFromError(err))

		canceled, stop := context.WithCancel(t.Context())
		stop()
		_, err = FindLeader(canceled, cfg, "")
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, ReasonContextCanceled, ReasonCodeFromError(err))
		require.Equal(t, 21*time.Second, time.Since(start))
	})
}

func TestRevisionSearchClassifiesLastFailure(t *testing.T) {
	t.Parallel()
	missing := errors.New("no leader")
	for _, tc := range []struct {
		name              string
		policy            LeaderSearchPolicy
		primary, fallback error
		reason            string
		revisions         []string
	}{
		{name: "optional fallback is absent", policy: NewLeaderSearchPolicy(testGreenRevision, "", "Green", "Blue"),
			primary: context.Canceled, reason: ReasonContextCanceled, revisions: []string{testGreenRevision}},
		{name: "original Blue is a concrete fallback", policy: NewLeaderSearchPolicyForRevisions(testGreenRevision, "", "Green", "Blue"),
			primary: context.Canceled, fallback: missing, reason: ReasonFallbackLeaderNotFound, revisions: []string{testGreenRevision, ""}},
		{name: "deadline while checking Blue", policy: NewLeaderSearchPolicyForRevisions(testGreenRevision, "", "Green", "Blue"),
			primary: missing, fallback: context.DeadlineExceeded, reason: ReasonDeadlineExceeded, revisions: []string{testGreenRevision, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var revisions []string
			result := ResolveLeaderWithPolicyUsing(t.Context(), &ExecutorConfig{}, tc.policy, func(_ context.Context, _ *ExecutorConfig, revision string) (string, error) {
				revisions = append(revisions, revision)
				if len(revisions) == 1 {
					return "", tc.primary
				}
				return "", tc.fallback
			})
			require.Equal(t, tc.revisions, revisions)
			require.Equal(t, len(revisions), result.AttemptsUsed)
			require.ErrorIs(t, result.PrimaryError, tc.primary)
			require.ErrorIs(t, result.FallbackError, tc.fallback)
			require.Equal(t, tc.reason, result.ReasonCode)
			require.Empty(t, result.Value)
		})
	}
}
