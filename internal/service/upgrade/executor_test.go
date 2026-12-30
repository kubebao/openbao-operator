package upgrade

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

func TestRunExecutor(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorContains(t, RunExecutor(ctx, logr.Discard(), nil), "config is required")
	cfg := &ExecutorConfig{
		ClusterNamespace: "ns", ClusterName: "vault", ClusterReplicas: 3, VoterRevision: "retained",
		StepDownPod: "vault-retained-2",
		Action:      "bluegreen-promote-green-voters", JWTAuthRole: "role", JWTToken: "test", Timeout: time.Minute,
	}
	require.ErrorContains(t, RunExecutor(ctx, logr.Discard(), cfg), "unsupported action")
	cfg.Action = ExecutorActionRollingStepDownLeader
	err := RunExecutor(ctx, logr.Discard(), cfg)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "failed to find leader")
}
