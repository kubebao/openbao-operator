package upgrade

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

type fakeRaftPeerDemoter struct {
	errByServerID map[string]error
	calls         []string
}

func (f *fakeRaftPeerDemoter) DemoteRaftPeer(_ context.Context, serverID string) error {
	f.calls = append(f.calls, serverID)
	if f.errByServerID == nil {
		return nil
	}
	return f.errByServerID[serverID]
}

type fakeLeaderTransferClient struct {
	readConfigFn func(context.Context) (*portopenbao.RaftConfigurationResponse, error)
	demoteFn     func(context.Context, string) error
	stepDownFn   func(context.Context) error
}

func (f *fakeLeaderTransferClient) ReadRaftConfiguration(ctx context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	if f.readConfigFn != nil {
		return f.readConfigFn(ctx)
	}
	return nil, nil
}

func (f *fakeLeaderTransferClient) DemoteRaftPeer(ctx context.Context, serverID string) error {
	if f.demoteFn != nil {
		return f.demoteFn(ctx, serverID)
	}
	return nil
}

func (f *fakeLeaderTransferClient) StepDown(ctx context.Context) error {
	if f.stepDownFn != nil {
		return f.stepDownFn(ctx)
	}
	return nil
}

func TestIsBenignDemoteError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil",
			err:  nil,
			want: false,
		},
		{
			name: "already a non-voter",
			err:  portopenbao.ErrAlreadyNonVoter,
			want: true,
		},
		{
			name: "already non-voter",
			err:  portopenbao.ErrAlreadyNonVoter,
			want: true,
		},
		{
			name: "non-benign error",
			err:  errors.New("permission denied"),
			want: false,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := raftops.IsBenignDemoteError(tt.err); got != tt.want {
				t.Fatalf("raftops.IsBenignDemoteError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDemoteAllBluePods(t *testing.T) {
	t.Parallel()

	t.Run("ignores benign demote errors", func(t *testing.T) {
		t.Parallel()

		cfg := &ExecutorConfig{
			ClusterName:     "cluster",
			BlueRevision:    "blue",
			ClusterReplicas: 3,
		}
		demoter := &fakeRaftPeerDemoter{
			errByServerID: map[string]error{
				"cluster-blue-0": portopenbao.ErrAlreadyNonVoter,
				"cluster-blue-1": portopenbao.ErrAlreadyNonVoter,
			},
		}

		err := raftops.DemoteAllBluePods(context.Background(), logr.Discard(), cfg, demoter)
		if err != nil {
			t.Fatalf("raftops.DemoteAllBluePods() unexpected error: %v", err)
		}

		if len(demoter.calls) != int(cfg.ClusterReplicas) {
			t.Fatalf("raftops.DemoteAllBluePods() called DemoteRaftPeer %d times, want %d", len(demoter.calls), cfg.ClusterReplicas)
		}
	})

	t.Run("returns error on non-benign demote failure", func(t *testing.T) {
		t.Parallel()

		cfg := &ExecutorConfig{
			ClusterName:     "cluster",
			BlueRevision:    "blue",
			ClusterReplicas: 3,
		}
		demoter := &fakeRaftPeerDemoter{
			errByServerID: map[string]error{
				"cluster-blue-1": portopenbao.NewAPIError("raft demote request failed", http.StatusForbidden, nil),
			},
		}

		err := raftops.DemoteAllBluePods(context.Background(), logr.Discard(), cfg, demoter)
		if err == nil {
			t.Fatalf("raftops.DemoteAllBluePods() expected error, got nil")
		}

		wantSnippet := "cluster-blue-1"
		if !strings.Contains(err.Error(), wantSnippet) {
			t.Fatalf("raftops.DemoteAllBluePods() error = %q, want snippet %q", err.Error(), wantSnippet)
		}
	})
}

func TestDemoteBlueVotersExceptLeader(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName:     "cluster",
		ClusterReplicas: 3,
		BlueRevision:    "blue",
	}
	leaderID := "cluster-blue-0"

	config := &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{
			Servers: []portopenbao.RaftServer{
				{NodeID: "cluster-blue-0", Address: "cluster-blue-0.cluster.ns.svc:8201", Voter: true, Leader: true},
				{NodeID: "cluster-blue-1", Address: "cluster-blue-1.cluster.ns.svc:8201", Voter: true},
				{NodeID: "cluster-blue-2", Address: "cluster-blue-2.cluster.ns.svc:8201", Voter: false},
				{NodeID: "cluster-green-0", Address: "cluster-green-0.cluster.ns.svc:8201", Voter: true},
			},
		},
	}

	demoter := &fakeRaftPeerDemoter{
		errByServerID: map[string]error{
			"cluster-blue-1": portopenbao.ErrAlreadyNonVoter,
		},
	}

	err := raftops.DemoteBlueVotersExceptLeader(context.Background(), logr.Discard(), cfg, demoter, config, leaderID)
	if err != nil {
		t.Fatalf("raftops.DemoteBlueVotersExceptLeader() unexpected error: %v", err)
	}

	if len(demoter.calls) != 1 {
		t.Fatalf("raftops.DemoteBlueVotersExceptLeader() called DemoteRaftPeer %d times, want 1", len(demoter.calls))
	}
	if demoter.calls[0] != "cluster-blue-1" {
		t.Fatalf("raftops.DemoteBlueVotersExceptLeader() called DemoteRaftPeer for %q, want %q", demoter.calls[0], "cluster-blue-1")
	}
}

func TestDemoteBlueVotersExceptLeaderFatal(t *testing.T) {
	t.Parallel()

	cfg := &ExecutorConfig{
		ClusterName:     "cluster",
		ClusterReplicas: 3,
		BlueRevision:    "blue",
	}
	config := &portopenbao.RaftConfigurationResponse{
		Config: portopenbao.RaftConfiguration{
			Servers: []portopenbao.RaftServer{
				{NodeID: "cluster-blue-0", Voter: true, Leader: true},
				{NodeID: "cluster-blue-1", Voter: true},
			},
		},
	}
	demoter := &fakeRaftPeerDemoter{
		errByServerID: map[string]error{
			"cluster-blue-1": portopenbao.NewAPIError("raft demote request failed", http.StatusForbidden, nil),
		},
	}

	err := raftops.DemoteBlueVotersExceptLeader(
		context.Background(),
		logr.Discard(),
		cfg,
		demoter,
		config,
		"cluster-blue-0",
	)
	if err == nil {
		t.Fatalf("raftops.DemoteBlueVotersExceptLeader() error=nil, want fatal demote error")
	}
	if gotReason := raftops.ReasonCodeFromError(err); gotReason != raftops.ReasonDemoteFatal {
		t.Fatalf("raftops.DemoteBlueVotersExceptLeader() reason=%q, want %q", gotReason, raftops.ReasonDemoteFatal)
	}
}

func TestClassifyDemoteError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want raftops.BenignErrorClassification
	}{
		{
			name: "benign already non-voter",
			err:  portopenbao.ErrAlreadyNonVoter,
			want: raftops.BenignErrorClassificationBenign,
		},
		{
			name: "fatal permission denied",
			err:  portopenbao.NewAPIError("raft demote request failed", http.StatusForbidden, nil),
			want: raftops.BenignErrorClassificationFatal,
		},
		{
			name: "retryable transport failure",
			err:  errors.New("connection reset by peer"),
			want: raftops.BenignErrorClassificationRetryable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := raftops.ClassifyDemoteError(tt.err); got != tt.want {
				t.Fatalf("raftops.ClassifyDemoteError()=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestClassifyStepDownError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want raftops.BenignErrorClassification
	}{
		{
			name: "fatal forbidden",
			err:  portopenbao.NewAPIError("step-down request failed", http.StatusForbidden, nil),
			want: raftops.BenignErrorClassificationFatal,
		},
		{
			name: "retryable io timeout",
			err:  errors.New("i/o timeout"),
			want: raftops.BenignErrorClassificationRetryable,
		},
		{
			name: "nil",
			err:  nil,
			want: raftops.BenignErrorClassificationBenign,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := raftops.ClassifyStepDownError(tt.err); got != tt.want {
				t.Fatalf("raftops.ClassifyStepDownError()=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnsureGreenLeaderBySteppingDownBlueWithFuncs(t *testing.T) {
	t.Parallel()

	t.Run("retries exhausted has deterministic reason", func(t *testing.T) {
		t.Parallel()

		cfg := &ExecutorConfig{
			ClusterName:     "cluster",
			BlueRevision:    "blue",
			GreenRevision:   "green",
			ClusterReplicas: 3,
		}
		blueLeaderConfig := &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "cluster-blue-0", Leader: true, Voter: true},
					{NodeID: "cluster-blue-1", Voter: true},
				},
			},
		}

		demoteCalls := 0
		stepDownCalls := 0
		waitCalls := 0
		fakeClient := &fakeLeaderTransferClient{
			readConfigFn: func(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
				return blueLeaderConfig, nil
			},
			demoteFn: func(context.Context, string) error {
				demoteCalls++
				return nil
			},
			stepDownFn: func(context.Context) error {
				stepDownCalls++
				return nil
			},
		}

		resolveClient := func(context.Context, string) (raftops.LeaderTransferClient, error) {
			return fakeClient, nil
		}
		waitForLeader := func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error) {
			waitCalls++
			return "https://cluster-blue-0", nil
		}

		_, err := raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs(
			context.Background(),
			logr.Discard(),
			cfg,
			"https://cluster-blue-0",
			raftops.RetryPolicy{MaxAttempts: 2},
			resolveClient,
			waitForLeader,
		)
		if err == nil {
			t.Fatalf("raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs() error=nil, want retries exhausted")
		}
		if gotReason := raftops.ReasonCodeFromError(err); gotReason != raftops.ReasonLeaderTransferRetriesExhausted {
			t.Fatalf("raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs() reason=%q, want %q", gotReason, raftops.ReasonLeaderTransferRetriesExhausted)
		}
		if demoteCalls != 2 {
			t.Fatalf("demoteCalls=%d, want 2", demoteCalls)
		}
		if stepDownCalls != 2 {
			t.Fatalf("stepDownCalls=%d, want 2", stepDownCalls)
		}
		if waitCalls != 2 {
			t.Fatalf("waitCalls=%d, want 2", waitCalls)
		}
	})

	t.Run("fatal stepdown fails fast", func(t *testing.T) {
		t.Parallel()

		cfg := &ExecutorConfig{
			ClusterName:     "cluster",
			BlueRevision:    "blue",
			GreenRevision:   "green",
			ClusterReplicas: 3,
		}
		blueLeaderConfig := &portopenbao.RaftConfigurationResponse{
			Config: portopenbao.RaftConfiguration{
				Servers: []portopenbao.RaftServer{
					{NodeID: "cluster-blue-0", Leader: true, Voter: true},
					{NodeID: "cluster-blue-1", Voter: true},
				},
			},
		}

		waitCalls := 0
		fakeClient := &fakeLeaderTransferClient{
			readConfigFn: func(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
				return blueLeaderConfig, nil
			},
			demoteFn: func(context.Context, string) error {
				return nil
			},
			stepDownFn: func(context.Context) error {
				return portopenbao.NewAPIError("step-down request failed", http.StatusForbidden, nil)
			},
		}

		resolveClient := func(context.Context, string) (raftops.LeaderTransferClient, error) {
			return fakeClient, nil
		}
		waitForLeader := func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error) {
			waitCalls++
			return "", nil
		}

		_, err := raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs(
			context.Background(),
			logr.Discard(),
			cfg,
			"https://cluster-blue-0",
			raftops.RetryPolicy{MaxAttempts: 3},
			resolveClient,
			waitForLeader,
		)
		if err == nil {
			t.Fatalf("raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs() error=nil, want stepdown fatal")
		}
		if gotReason := raftops.ReasonCodeFromError(err); gotReason != raftops.ReasonStepDownFatal {
			t.Fatalf("raftops.EnsureGreenLeaderBySteppingDownBlueWithFuncs() reason=%q, want %q", gotReason, raftops.ReasonStepDownFatal)
		}
		if waitCalls != 0 {
			t.Fatalf("waitCalls=%d, want 0", waitCalls)
		}
	})
}
