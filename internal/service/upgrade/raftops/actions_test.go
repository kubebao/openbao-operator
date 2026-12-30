package raftops

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const testRollingLeaderURL0 = "https://vault-0"

type rollingStepDownStubClient struct {
	stepDownCalls int
	stepDownErr   error
}

func (c *rollingStepDownStubClient) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	return nil, nil
}

func (c *rollingStepDownStubClient) DemoteRaftPeer(context.Context, string) error {
	return nil
}

func (c *rollingStepDownStubClient) StepDown(ctx context.Context) error {
	c.stepDownCalls++
	return c.stepDownErr
}

func TestRunRollingStepDownLeaderWithFuncs(t *testing.T) {
	t.Parallel()
	const next = "https://vault-1"
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterReplicas: 3, BlueRevision: "active-revision"}
	for _, tc := range []struct {
		name                    string
		maxAttempts             int
		firstError              error
		elections               []string
		wantAttempts, wantWaits int
		wantError               string
		wantFatal               bool
	}{
		{name: "same leader then a new one", maxAttempts: 3, elections: []string{testRollingLeaderURL0, next},
			wantAttempts: 2, wantWaits: 2},
		{name: "no URL then a new leader", maxAttempts: 2, elections: []string{" ", next}, wantAttempts: 2, wantWaits: 2},
		{name: "retryable error rescans before waiting", maxAttempts: 2, firstError: errors.New("connection lost"),
			elections: []string{next}, wantAttempts: 2, wantWaits: 1},
		{name: "bounded same leader retries", maxAttempts: 3, wantAttempts: 3, wantWaits: 3,
			wantError: "leader step-down did not transfer leadership after 3 attempts"},
		{name: "default budget", wantAttempts: 10, wantWaits: 10,
			wantError: "leader step-down did not transfer leadership after 10 attempts"},
		{name: "fatal step-down stops immediately", maxAttempts: 3, wantAttempts: 1, wantFatal: true,
			firstError: portopenbao.NewAPIError("step-down forbidden", http.StatusForbidden, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var searches, waits int
			var clients []*rollingStepDownStubClient
			find := func(_ context.Context, _ *ExecutorConfig, revision string) (string, error) {
				require.Equal(t, cfg.BlueRevision, revision)
				searches++
				return testRollingLeaderURL0, nil
			}
			resolve := func(_ context.Context, url string) (LeaderTransferClient, error) {
				require.Equal(t, testRollingLeaderURL0, url)
				client := &rollingStepDownStubClient{}
				if len(clients) == 0 {
					client.stepDownErr = tc.firstError
				}
				clients = append(clients, client)
				return client, nil
			}
			wait := func(_ context.Context, _ logr.Logger, _ *ExecutorConfig, previous string) (string, error) {
				require.Equal(t, testRollingLeaderURL0, previous)
				waits++
				if waits <= len(tc.elections) {
					return tc.elections[waits-1], nil
				}
				return previous, nil
			}
			err := runRollingStepDownLeaderWithFuncs(t.Context(), logr.Discard(), cfg,
				RetryPolicy{MaxAttempts: tc.maxAttempts}, find, resolve, wait)
			switch {
			case tc.wantError != "":
				require.EqualError(t, err, tc.wantError)
			case tc.wantFatal:
				require.ErrorIs(t, err, tc.firstError)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantAttempts, searches)
			require.Equal(t, tc.wantWaits, waits)
			require.Len(t, clients, tc.wantAttempts)
			for _, client := range clients {
				require.Equal(t, 1, client.stepDownCalls)
			}
		})
	}
}

func TestCheckGreenPresence(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{ClusterName: "vault", ClusterNamespace: "default", GreenRevision: testGreenRevision, ClusterReplicas: 2, BlueReplicas: 5}
	for _, tc := range []struct {
		name     string
		ordinals []int32
		readErr  error
		wantErr  string
	}{
		{name: "both Green peers", ordinals: []int32{0, 1}},
		{name: "one Green peer missing", ordinals: []int32{0}, wantErr: "missing=1"},
		{name: "ordinal prefix", ordinals: []int32{0, 10}, wantErr: "missing=1"},
		{name: "missing first", ordinals: []int32{1, 2}, wantErr: "missing=1"},
		{name: "no Green", wantErr: "missing=2"},
		{name: "read failed", readErr: errors.New("disconnected"), wantErr: "failed to read Raft configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servers := repairTestServers(cfg, cfg.BlueRevision, true, 0)
			servers[0].Leader = true
			servers = append(servers, repairTestServers(cfg, cfg.GreenRevision, false, tc.ordinals...)...)
			if len(servers) > 1 {
				servers[len(servers)-1].NodeID = "recovered"
			}
			reader := &raftPeerPromoterStub{
				config:    &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Servers: servers}},
				configErr: tc.readErr,
			}
			err := checkGreenPresence(t.Context(), logr.Discard(), cfg, reader)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Equal(t, 1, reader.readCalls)
			require.Zero(t, reader.promoteCalls)
		})
	}
}
