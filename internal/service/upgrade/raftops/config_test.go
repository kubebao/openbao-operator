package raftops

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

func TestOnlyRollingStepDownIsExecutable(t *testing.T) {
	t.Parallel()
	cfg := &ExecutorConfig{
		ClusterNamespace: "ns", ClusterName: "vault", ClusterReplicas: 3, Action: ExecutorActionRollingStepDownLeader,
		StepDownPod: "vault-0", JWTAuthRole: "role", JWTToken: "test", Timeout: time.Minute,
	}
	require.NoError(t, cfg.Validate())
	cfg.VoterRevision = "retained"
	cfg.StepDownPod = "vault-retained-0"
	require.NoError(t, cfg.Validate())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, RunRollingStepDownLeader(ctx, logr.Discard(), cfg), context.Canceled)
	for _, action := range []string{
		"", "unknown", "bluegreen-join-green-nonvoters", "bluegreen-wait-green-synced",
		"bluegreen-promote-green-voters", "bluegreen-demote-blue-nonvoters-stepdown",
		"bluegreen-remove-blue-peers", "bluegreen-remove-green-peers", "bluegreen-repair-consensus",
	} {
		cfg.Action = action
		require.ErrorContains(t, cfg.Validate(), "unsupported action")
		require.ErrorContains(t, RunRollingStepDownLeader(ctx, logr.Discard(), cfg), "unsupported action")
	}
}

func TestExecutorRejectsIncompleteConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*ExecutorConfig)
	}{
		{"missing namespace", func(c *ExecutorConfig) { c.ClusterNamespace = "" }},
		{"missing cluster", func(c *ExecutorConfig) { c.ClusterName = "  " }},
		{"no voters", func(c *ExecutorConfig) { c.ClusterReplicas = 0 }},
		{"negative population", func(c *ExecutorConfig) { c.ClusterReplicas = -1 }},
		{"missing target", func(c *ExecutorConfig) { c.StepDownPod = "" }},
		{"different voter pool", func(c *ExecutorConfig) { c.VoterRevision = "rev" }},
		{"outside population", func(c *ExecutorConfig) { c.StepDownPod = "vault-3" }},
		{"missing role", func(c *ExecutorConfig) { c.JWTAuthRole = "" }},
		{"missing JWT", func(c *ExecutorConfig) { c.JWTToken = "  " }},
		{"invalid strategy", func(c *ExecutorConfig) { c.JWTAuthStrategy = "unsupported" }},
		{"invalid timeout", func(c *ExecutorConfig) { c.Timeout = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ExecutorConfig{
				ClusterNamespace: "ns", ClusterName: "vault", ClusterReplicas: 3, Action: ExecutorActionRollingStepDownLeader,
				StepDownPod: "vault-0", JWTAuthRole: "role", JWTToken: "test", Timeout: time.Minute,
			}
			tc.change(cfg)
			require.Error(t, cfg.Validate())
		})
	}
}
