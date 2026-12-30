package raftops

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type raftPeerPromoterStub struct {
	promoteErr  error
	config      *portopenbao.RaftConfigurationResponse
	configErr   error
	readResults []raftConfigReadResult

	promoteCalls int
	readCalls    int
}

type raftConfigReadResult struct {
	config *portopenbao.RaftConfigurationResponse
	err    error
}

func (s *raftPeerPromoterStub) PromoteRaftPeer(context.Context, string) error {
	s.promoteCalls++
	return s.promoteErr
}

func (s *raftPeerPromoterStub) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	index := s.readCalls
	s.readCalls++
	if index < len(s.readResults) {
		return s.readResults[index].config, s.readResults[index].err
	}
	return s.config, s.configErr
}

func TestVoterVerificationWaitBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reader := &raftPeerPromoterStub{config: raftConfigWithServer(false)}
		voter, err := waitForRaftServerVoter(t.Context(), reader, "node-1", promotionVerificationPolicy())
		require.NoError(t, err)
		require.False(t, voter)
		require.Equal(t, 60, reader.readCalls)
		require.Equal(t, 59*time.Second, time.Since(start), "verification waits only between reads")

		reader = &raftPeerPromoterStub{config: raftConfigWithServer(false),
			readResults: []raftConfigReadResult{{err: errors.New("initial read failure")}}}
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		voter, err = waitForRaftServerVoter(ctx, reader, "node-1", promotionVerificationPolicy())
		require.False(t, voter)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "initial read failure")
		require.Equal(t, 2, reader.readCalls)
	})
}

func TestPromoteRaftPeerAndVerify(t *testing.T) {
	t.Parallel()

	promoteErr := errors.New("server is not a non-voter")
	verifyPolicy := RetryPolicy{MaxAttempts: 3}

	tests := []struct {
		name              string
		client            *raftPeerPromoterStub
		wantAlreadyVoter  bool
		wantErr           bool
		wantErrContains   string
		wantReadCalls     int
		wantOriginalError bool
	}{
		{
			name: "promote success verifies raft config",
			client: &raftPeerPromoterStub{
				config: raftConfigWithServer(true),
			},
			wantReadCalls: 1,
		},
		{
			name: "promote success waits for raft config to converge",
			client: &raftPeerPromoterStub{
				readResults: []raftConfigReadResult{
					{config: raftConfigWithServer(false)},
					{config: raftConfigWithServer(true)},
				},
			},
			wantReadCalls: 2,
		},
		{
			name: "promote success fails when raft config does not converge",
			client: &raftPeerPromoterStub{
				config: raftConfigWithServer(false),
			},
			wantErr:         true,
			wantErrContains: "did not become a voter after promote request",
			wantReadCalls:   3,
		},
		{
			name: "promote success reports raft config verification errors",
			client: &raftPeerPromoterStub{
				configErr: errors.New("configuration unavailable"),
			},
			wantErr:         true,
			wantErrContains: "failed to verify raft voter state after promote request",
			wantReadCalls:   3,
		},
		{
			name: "promote error is benign when raft config confirms voter",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				config:     raftConfigWithServer(true),
			},
			wantAlreadyVoter: true,
			wantReadCalls:    1,
		},
		{
			name: "promote already voter error is benign when raft config confirms voter",
			client: &raftPeerPromoterStub{
				promoteErr: portopenbao.ErrAlreadyVoter,
				config:     raftConfigWithServer(true),
			},
			wantAlreadyVoter: true,
			wantReadCalls:    1,
		},
		{
			name: "promote already voter error waits for raft config to converge",
			client: &raftPeerPromoterStub{
				promoteErr: portopenbao.ErrAlreadyVoter,
				readResults: []raftConfigReadResult{
					{config: raftConfigWithServer(false)},
					{config: raftConfigWithServer(true)},
				},
			},
			wantAlreadyVoter: true,
			wantReadCalls:    2,
		},
		{
			name: "promote already voter error is returned when raft config does not confirm voter",
			client: &raftPeerPromoterStub{
				promoteErr: portopenbao.ErrAlreadyVoter,
				config:     raftConfigWithServer(false),
			},
			wantErr:           true,
			wantReadCalls:     3,
			wantOriginalError: false,
		},
		{
			name: "promote error is benign when raft config converges to voter after stale read",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				readResults: []raftConfigReadResult{
					{config: raftConfigWithServer(false)},
					{config: raftConfigWithServer(true)},
				},
			},
			wantAlreadyVoter: true,
			wantReadCalls:    2,
		},
		{
			name: "promote error is benign when raft config read recovers and confirms voter",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				readResults: []raftConfigReadResult{
					{err: errors.New("configuration unavailable")},
					{config: raftConfigWithServer(true)},
				},
			},
			wantAlreadyVoter: true,
			wantReadCalls:    2,
		},
		{
			name: "promote error is returned when raft config does not confirm voter",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				config:     raftConfigWithServer(false),
			},
			wantErr:           true,
			wantReadCalls:     3,
			wantOriginalError: true,
		},
		{
			name: "promote error is returned when raft config read recovers but does not confirm voter",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				readResults: []raftConfigReadResult{
					{err: errors.New("configuration unavailable")},
					{config: raftConfigWithServer(false)},
				},
			},
			wantErr:           true,
			wantReadCalls:     3,
			wantOriginalError: true,
		},
		{
			name: "verification error preserves promote failure context",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				configErr:  errors.New("configuration unavailable"),
			},
			wantErr:           true,
			wantErrContains:   "failed to verify raft voter state after promote error",
			wantReadCalls:     3,
			wantOriginalError: true,
		},
		{
			name: "last verification error is returned when retries are exhausted",
			client: &raftPeerPromoterStub{
				promoteErr: promoteErr,
				readResults: []raftConfigReadResult{
					{err: errors.New("first read failed")},
					{err: errors.New("middle read failed")},
					{err: errors.New("last read failed")},
				},
			},
			wantErr:           true,
			wantErrContains:   "last read failed",
			wantReadCalls:     3,
			wantOriginalError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			alreadyVoter, err := promoteRaftPeerAndVerify(t.Context(), tt.client, "node-1", verifyPolicy)
			require.Equal(t, tt.wantAlreadyVoter, alreadyVoter)
			require.Equal(t, 1, tt.client.promoteCalls)
			require.Equal(t, tt.wantReadCalls, tt.client.readCalls)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tt.wantErrContains != "" {
				require.ErrorContains(t, err, tt.wantErrContains)
			}
			if tt.wantOriginalError {
				require.ErrorIs(t, err, promoteErr)
			}
		})
	}
}

func raftConfigWithServer(voter bool) *portopenbao.RaftConfigurationResponse {
	return &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{
			Servers: []portopenbao.RaftServer{
				{
					NodeID: "node-1",
					Voter:  voter,
				},
			},
		},
	}
}
