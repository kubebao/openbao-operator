package raftops

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	testBlueRevision    = "blue"
	testGreenRevision   = "green"
	testGreenLeaderURL0 = "https://vault-green-0"
	testGreenLeaderURL1 = "https://vault-green-1"
)

type transferPeer struct {
	calls     *[]string
	leader    string
	members   []portopenbao.RaftServer
	readErr   error
	demoteErr error
	stepErr   error
}

func (p *transferPeer) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	*p.calls = append(*p.calls, "read")
	if p.readErr != nil {
		return nil, p.readErr
	}
	if p.members != nil {
		return &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: p.members}}, nil
	}
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default"}
	servers := repairTestServers(cfg, testGreenRevision, true, 0, 1, 2)
	servers = append(servers, repairTestServers(cfg, "", true, 3)...)
	if p.leader != "vault-green-0" {
		servers = append(servers, portopenbao.RaftServer{NodeID: p.leader, Address: p.leader + ".vault.default.svc:8201", Voter: true})
	}
	for i := range servers {
		servers[i].Leader = servers[i].NodeID == p.leader
	}
	return &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}}, nil
}

func (p *transferPeer) DemoteRaftPeer(_ context.Context, id string) error {
	*p.calls = append(*p.calls, "demote "+id)
	return p.demoteErr
}

func (p *transferPeer) StepDown(context.Context) error {
	*p.calls = append(*p.calls, "step down")
	return p.stepErr
}

func TestTransferRequiresUnambiguousMembership(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", GreenRevision: testGreenRevision, ClusterReplicas: 3, BlueReplicas: 5}
	green := portopenbao.RaftServer{NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Leader: true, Voter: true}
	blue := portopenbao.RaftServer{NodeID: "vault-4", Address: "vault-4.vault.default.svc:8201", Leader: true, Voter: true}
	for _, tc := range []struct {
		name    string
		servers []portopenbao.RaftServer
	}{
		{"different pool", []portopenbao.RaftServer{{NodeID: "vault-other-1", Address: "vault-other-1.vault.default.svc:8201", Leader: true, Voter: true}}},
		{"outside target", []portopenbao.RaftServer{{NodeID: "vault-green-4", Address: "vault-green-4.vault.default.svc:8201", Leader: true, Voter: true}}},
		{"stale voter count", []portopenbao.RaftServer{{NodeID: "vault-5", Address: "vault-5.vault.default.svc:8201", Leader: true, Voter: true}}},
		{"conflicting address", []portopenbao.RaftServer{{NodeID: green.NodeID, Address: "vault-0.vault.default.svc:8201", Leader: true, Voter: true}}},
		{"not a voter", []portopenbao.RaftServer{{NodeID: green.NodeID, Address: green.Address, Leader: true}}},
		{"two leaders", []portopenbao.RaftServer{green, blue}},
		{"conflicting peer", []portopenbao.RaftServer{blue, {NodeID: "vault-1", Address: "vault-green-1.vault.default.svc:8201", Voter: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			peer := &transferPeer{calls: &calls, members: tc.servers}
			client, err := EnsureGreenLeaderBySteppingDownBlueWithFuncs(t.Context(), logr.Discard(), cfg, testGreenLeaderURL0, RetryPolicy{MaxAttempts: 1}, func(context.Context, string) (LeaderTransferClient, error) { return peer, nil }, func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error) {
				calls = append(calls, "wait")
				return "", nil
			})
			require.Error(t, err)
			require.Nil(t, client)
			require.Equal(t, ReasonLeaderTransferStateFailed, ReasonCodeFromError(err))
			require.Equal(t, []string{"read"}, calls)
		})
	}
}

func TestTransferRechecksMembershipBeforeReturningClient(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", GreenRevision: testGreenRevision, ClusterReplicas: 3, BlueReplicas: 5}
	for _, tc := range []struct {
		name     string
		attempts int
		stepErr  error
	}{
		{name: "last wait cannot confirm leadership", attempts: 1},
		{name: "fresh confirmation", attempts: 2},
		{name: "ambiguous step-down still observes election", attempts: 2, stepErr: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			blue := &transferPeer{calls: &calls, leader: "vault-4", stepErr: tc.stepErr}
			green := &transferPeer{calls: &calls, leader: "vault-green-0"}
			resolve := func(_ context.Context, url string) (LeaderTransferClient, error) {
				calls = append(calls, "resolve "+url)
				if url == testGreenLeaderURL0 {
					return green, nil
				}
				return blue, nil
			}
			wait := func(_ context.Context, _ logr.Logger, _ *ExecutorConfig, url string) (string, error) {
				calls = append(calls, "wait "+url)
				return testGreenLeaderURL0, nil
			}
			client, err := EnsureGreenLeaderBySteppingDownBlueWithFuncs(t.Context(), logr.Discard(), cfg,
				testRollingLeaderURL0, RetryPolicy{MaxAttempts: tc.attempts}, resolve, wait)
			expected := []string{"resolve " + testRollingLeaderURL0, "read", "demote vault-3", "step down", "wait " + testRollingLeaderURL0}
			if tc.attempts == 1 {
				require.Equal(t, ReasonLeaderTransferRetriesExhausted, ReasonCodeFromError(err))
				require.Nil(t, client)
			} else {
				require.NoError(t, err)
				require.Same(t, green, client)
				expected = append(expected, "resolve "+testGreenLeaderURL0, "read")
			}
			require.Equal(t, expected, calls)
		})
	}
}

func TestTransferStopsAtFailedStep(t *testing.T) {
	t.Parallel()
	forbidden := portopenbao.NewAPIError("not allowed", http.StatusForbidden, nil)
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", GreenRevision: testGreenRevision, ClusterReplicas: 3, BlueReplicas: 5}
	sequence := []string{"resolve", "read", "demote vault-3", "step down", "wait"}
	for _, tc := range []struct {
		stage                                            string
		resolveErr, readErr, demoteErr, stepErr, waitErr error
		want                                             string
		steps                                            int
	}{
		{stage: "ResolveCurrentLeader", resolveErr: forbidden, want: ReasonLeaderTransferStateFailed, steps: 1},
		{stage: "InspectRaftConfig", readErr: forbidden, want: ReasonLeaderTransferStateFailed, steps: 2},
		{stage: "BiasElection", demoteErr: forbidden, want: ReasonLeaderTransferStateFailed, steps: 3},
		{stage: "StepDown", stepErr: forbidden, want: ReasonStepDownFatal, steps: 4},
		{stage: "AwaitNewLeader", waitErr: forbidden, want: ReasonLeaderTransferStateFailed, steps: 5},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			var calls []string
			peer := &transferPeer{calls: &calls, leader: "vault-0", readErr: tc.readErr, demoteErr: tc.demoteErr, stepErr: tc.stepErr}
			resolve := func(context.Context, string) (LeaderTransferClient, error) {
				calls = append(calls, "resolve")
				return peer, tc.resolveErr
			}
			wait := func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error) {
				calls = append(calls, "wait")
				return "", tc.waitErr
			}
			client, err := EnsureGreenLeaderBySteppingDownBlueWithFuncs(t.Context(), logr.Discard(), cfg,
				testRollingLeaderURL0, RetryPolicy{MaxAttempts: 2}, resolve, wait)
			require.Nil(t, client)
			require.ErrorIs(t, err, forbidden)
			require.ErrorContains(t, err, "leader transfer state "+tc.stage+" failed")
			require.Equal(t, tc.want, ReasonCodeFromError(err))
			require.Equal(t, sequence[:tc.steps], calls)
		})
	}
}

type demoterStub struct {
	calls []string
	errs  map[string]error
}

func (d *demoterStub) DemoteRaftPeer(_ context.Context, serverID string) error {
	d.calls = append(d.calls, serverID)
	if d.errs == nil {
		return nil
	}
	return d.errs[serverID]
}

func TestDemoteBlueVotersExceptLeader(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName: "vault", ClusterNamespace: "default",
		BlueRevision:    testBlueRevision,
		GreenRevision:   testGreenRevision,
		ClusterReplicas: 3,
	}
	config := &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{
			Servers: []portopenbao.RaftServer{
				{NodeID: "vault-blue-0", Address: "vault-blue-0.vault.default.svc:8201", Leader: true, Voter: true},
				{NodeID: "vault-blue-1", Address: "vault-blue-1.vault.default.svc:8201", Voter: true},
				{NodeID: "vault-blue-2", Address: "vault-blue-2.vault.default.svc:8201", Voter: false},
				{NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Voter: true},
			},
		},
	}

	peers, err := cfg.classifyPeers(config)
	require.NoError(t, err)
	t.Run("ignores peers already demoted", func(t *testing.T) {
		demoter := &demoterStub{errs: map[string]error{"vault-blue-1": portopenbao.ErrAlreadyNonVoter}}
		require.NoError(t, peers.biasElection(t.Context(), logr.Discard(), demoter))
		require.Equal(t, []string{"vault-blue-1"}, demoter.calls)
	})
	t.Run("demotes only non leader blue voters", func(t *testing.T) {
		t.Parallel()

		demoter := &demoterStub{}
		err := peers.biasElection(t.Context(), logr.Discard(), demoter)
		if err != nil {
			t.Fatalf("DemoteBlueVotersExceptLeader() error = %v, want nil", err)
		}
		if len(demoter.calls) != 1 || demoter.calls[0] != "vault-blue-1" {
			t.Fatalf("DemoteRaftPeer calls = %v, want [vault-blue-1]", demoter.calls)
		}
	})

	t.Run("retryable demote errors are tolerated", func(t *testing.T) {
		t.Parallel()

		demoter := &demoterStub{
			errs: map[string]error{
				"vault-blue-1": errors.New("temporary demote failure"),
			},
		}
		err := peers.biasElection(t.Context(), logr.Discard(), demoter)
		if err != nil {
			t.Fatalf("DemoteBlueVotersExceptLeader() error = %v, want nil", err)
		}
	})

	t.Run("fatal demote errors stop the transfer biasing", func(t *testing.T) {
		t.Parallel()

		demoter := &demoterStub{
			errs: map[string]error{
				"vault-blue-1": portopenbao.NewAPIError("raft demote request failed", http.StatusForbidden, nil),
			},
		}
		err := peers.biasElection(t.Context(), logr.Discard(), demoter)
		if err == nil {
			t.Fatalf("DemoteBlueVotersExceptLeader() error = nil, want fatal error")
		}
		if got := ReasonCodeFromError(err); got != ReasonDemoteFatal {
			t.Fatalf("ReasonCodeFromError() = %q, want %q", got, ReasonDemoteFatal)
		}
	})
}

func TestRaftLeaderInfoForRevision(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName: "openbao", ClusterNamespace: "default",
		BlueRevision:    "blue",
		ClusterReplicas: 3,
		GreenRevision:   testGreenRevision,
	}
	tests := []struct {
		name     string
		config   *portopenbao.RaftConfigurationResponse
		cfg      *ExecutorConfig
		wantID   string
		wantBlue bool
	}{
		{name: "nil config", cfg: cfg},
		{
			name: "nil executor config",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "openbao-blue-0", Address: "openbao-blue-0.openbao.default.svc:8201", Leader: true, Voter: true}},
			}},
		},
		{
			name: "no leader in config",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "openbao-blue-0", Address: "openbao-blue-0.openbao.default.svc:8201"}},
			}},
			cfg: cfg,
		},
		{
			name: "leader is blue by node id",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "openbao-blue-1", Address: "openbao-blue-1.openbao.default.svc:8201", Leader: true, Voter: true}},
			}},
			cfg:      cfg,
			wantID:   "openbao-blue-1",
			wantBlue: true,
		},
		{
			name: "leader is blue by address",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{
					NodeID:  "node-1",
					Address: "https://openbao-blue-2.openbao.default.svc:8201",
					Leader:  true, Voter: true,
				}},
			}},
			cfg:      cfg,
			wantID:   "node-1",
			wantBlue: true,
		},
		{
			name: "leader is Green by address",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "leader-id", Address: "openbao-green-1.openbao.default.svc:8201", Leader: true, Voter: true}},
			}},
			cfg:    cfg,
			wantID: "leader-id",
		},
		{
			name: "leader is Green by node id",
			config: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{{NodeID: "openbao-green-0", Address: "openbao-green-0.openbao.default.svc:8201", Leader: true, Voter: true}},
			}},
			cfg:    cfg,
			wantID: "openbao-green-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			peers, err := tt.cfg.classifyPeers(tt.config)
			if tt.wantID == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			gotID, gotBlue := peers.leader, peers.blueLeader
			if gotID != tt.wantID || gotBlue != tt.wantBlue {
				t.Fatalf(
					"raftLeaderInfo() = (%q, %v), want (%q, %v)",
					gotID,
					gotBlue,
					tt.wantID,
					tt.wantBlue,
				)
			}
		})
	}
}

func TestUnrevisionedBlueIdentityDoesNotMatchRevisionedGreen(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName: "vault", ClusterNamespace: "default",
		ClusterReplicas: 3,
		GreenRevision:   testGreenRevision,
	}
	config := &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{
			Servers: []portopenbao.RaftServer{
				{NodeID: "vault-0", Address: "vault-0.vault.default.svc:8201", Voter: true},
				{NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Leader: true, Voter: true},
				{NodeID: "cluster-uid-vault-1b8e6f3bc15eee28-1", Address: "vault-1b8e6f3bc15eee28-1.vault.default.svc:8201", Voter: false},
			},
		},
	}

	config.Config.Servers[2].Voter = true
	_, err := cfg.classifyPeers(config)
	require.ErrorContains(t, err, "outside the accepted")
	config.Config.Servers[2].Voter = false
	peers, err := cfg.classifyPeers(config)
	require.NoError(t, err)
	leaderID, leaderIsBlue := peers.leader, peers.blueLeader
	if leaderID != "vault-green-0" || leaderIsBlue {
		t.Fatalf("raftLeaderInfo() = (%q, %v), want (vault-green-0, false)", leaderID, leaderIsBlue)
	}

	demoter := &demoterStub{}
	if err := peers.biasElection(t.Context(), logr.Discard(), demoter); err != nil {
		t.Fatalf("DemoteBlueVotersExceptLeader() error = %v", err)
	}
	if len(demoter.calls) != 1 || demoter.calls[0] != "vault-0" {
		t.Fatalf("DemoteRaftPeer calls = %v, want [vault-0]", demoter.calls)
	}
}

func TestWaitForLeaderElectionWithFinderAndPolicy(t *testing.T) {
	cfg := &ExecutorConfig{BlueRevision: testBlueRevision, GreenRevision: testGreenRevision}
	t.Run("Green wins before a second Blue probe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			var probes []string
			outcome := WaitForLeaderElectionWithFinderAndPolicy(t.Context(), cfg, testRollingLeaderURL0, RetryPolicy{},
				func(_ context.Context, _ *ExecutorConfig, revision string) (string, bool) {
					probes = append(probes, revision)
					if revision == testBlueRevision {
						return testRollingLeaderURL0, true
					}
					return testGreenLeaderURL0, len(probes) == 3
				})
			require.Equal(t, []string{testGreenRevision, testBlueRevision, testGreenRevision}, probes)
			require.Equal(t, 500*time.Millisecond, time.Since(start))
			require.Equal(t, DecisionPathElectionObservedNewLeader, outcome.DecisionPath)
			require.Equal(t, ReasonElectionNewLeaderFound, outcome.ReasonCode)
			require.Equal(t, testGreenLeaderURL0, outcome.Value)
			require.NoError(t, outcome.WaitError)
		})
	})

	for _, tc := range []struct {
		name, path, reason, url string
		duration                time.Duration
	}{
		{"local timeout retains the last Blue observation", DecisionPathElectionObservedSameLeader, ReasonElectionSameLeaderSeen, testRollingLeaderURL0, 5 * time.Second},
		{"caller timeout rejects the same observation", DecisionPathDeadlineExceeded, ReasonDeadlineExceeded, "", 750 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.reason == ReasonDeadlineExceeded {
					limited, cancel := context.WithTimeout(ctx, tc.duration)
					defer cancel()
					ctx = limited
				}
				start := time.Now()
				outcome := WaitForLeaderElectionWithFinderAndPolicy(ctx, cfg, testRollingLeaderURL0, RetryPolicy{},
					func(_ context.Context, _ *ExecutorConfig, revision string) (string, bool) {
						return testRollingLeaderURL0, revision == testBlueRevision && time.Since(start) == 0
					})
				require.Equal(t, tc.duration, time.Since(start))
				require.Equal(t, tc.path, outcome.DecisionPath)
				require.Equal(t, tc.reason, outcome.ReasonCode)
				require.Equal(t, tc.url, outcome.Value)
				require.ErrorIs(t, outcome.WaitError, context.DeadlineExceeded)
			})
		})
	}
}

func TestWaitForNewLeaderURLWithFuncs(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{GreenRevision: testGreenRevision}
	timeout := NewExecutorReasonedError(ReasonElectionTimeout, "timed out", context.DeadlineExceeded)
	failure := NewExecutorReasonedError(ReasonLeaderTransferStateFailed, "leader election failed", errors.New("boom"))
	observed := LeaderElectionOutcome{DecisionPath: DecisionPathElectionObservedNewLeader, ReasonCode: ReasonElectionNewLeaderFound, Value: testGreenLeaderURL0}
	for _, tc := range []struct {
		name             string
		outcome          LeaderElectionOutcome
		cancel, fallback bool
		fallbackErr      error
		wantURL, reason  string
	}{
		{name: "returns observed leader without fallback", outcome: observed, wantURL: testGreenLeaderURL0},
		{name: "caller cancellation takes precedence", outcome: observed, cancel: true, reason: ReasonContextCanceled},
		{name: "same leader avoids fallback", wantURL: testRollingLeaderURL0,
			outcome: LeaderElectionOutcome{DecisionPath: DecisionPathElectionObservedSameLeader, Value: testRollingLeaderURL0, WaitError: timeout}},
		{name: "falls back after election timeout", fallback: true, wantURL: testGreenLeaderURL1,
			outcome: LeaderElectionOutcome{DecisionPath: DecisionPathElectionTimeout, WaitError: timeout}},
		{name: "non timeout wait errors return immediately", outcome: LeaderElectionOutcome{WaitError: failure}, reason: ReasonLeaderTransferStateFailed},
		{name: "blank leader triggers fallback", outcome: LeaderElectionOutcome{DecisionPath: DecisionPathElectionObservedNewLeader, Value: " "},
			fallback: true, fallbackErr: errors.New("leader absent"), reason: ReasonFallbackLeaderNotFound},
		{name: "fallback retains a classified error", fallback: true, fallbackErr: failure, reason: ReasonLeaderTransferStateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wait := func(context.Context, *ExecutorConfig, string) LeaderElectionOutcome {
				if tc.cancel {
					cancel()
				}
				return tc.outcome
			}
			called := false
			fallback := func(_ context.Context, _ logr.Logger, _ *ExecutorConfig, first, second string) (string, error) {
				require.Equal(t, testGreenRevision, first)
				require.Empty(t, second)
				called = true
				return testGreenLeaderURL1, tc.fallbackErr
			}
			url, err := WaitForNewLeaderURLWithFuncs(ctx, logr.Discard(), cfg, testRollingLeaderURL0, wait, fallback)
			require.Equal(t, tc.fallback, called)
			require.Equal(t, tc.wantURL, url)
			if tc.reason == "" {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.reason, ReasonCodeFromError(err))
			}
		})
	}
}

func TestTransferRequiresAllGreenVoters(t *testing.T) {
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", GreenRevision: testGreenRevision, ClusterReplicas: 3}
	for _, tc := range []struct {
		name string
		peer portopenbao.RaftServer
	}{
		{"unverified address", portopenbao.RaftServer{NodeID: "vault-green-1", Voter: true}},
		{"not promoted", portopenbao.RaftServer{NodeID: "vault-green-1", Address: "vault-green-1.vault.default.svc:8201"}},
		{"outside the accepted pool", portopenbao.RaftServer{NodeID: "vault-green-3", Address: "vault-green-3.vault.default.svc:8201", Voter: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			peer := &transferPeer{calls: &calls, members: []portopenbao.RaftServer{
				{NodeID: "vault-0", Address: "vault-0.vault.default.svc:8201", Voter: true},
				{NodeID: "vault-green-0", Address: "vault-green-0.vault.default.svc:8201", Voter: true, Leader: true},
				{NodeID: "vault-green-2", Address: "vault-green-2.vault.default.svc:8201", Voter: true},
				tc.peer,
			}}
			require.Error(t, DemoteAllBluePods(t.Context(), logr.Discard(), cfg, peer))
			require.Equal(t, []string{"read"}, calls)
			peer.members[0].Leader = true
			peer.members[1].Leader = false
			calls = nil
			_, err := EnsureGreenLeaderBySteppingDownBlueWithFuncs(t.Context(), logr.Discard(), cfg, testRollingLeaderURL0, RetryPolicy{MaxAttempts: 1}, func(context.Context, string) (LeaderTransferClient, error) { return peer, nil }, func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error) {
				return testGreenLeaderURL0, nil
			})
			require.Error(t, err)
			require.Equal(t, []string{"read"}, calls)
		})
	}
}
