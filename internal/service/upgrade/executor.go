package upgrade

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// RunExecutor bounds leader transfer to the configured Job timeout.
func RunExecutor(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	if cfg == nil {
		return fmt.Errorf("config is required")
	}

	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	logger = logger.WithValues(
		"action", cfg.Action,
		"cluster_namespace", cfg.ClusterNamespace,
		"cluster_name", cfg.ClusterName,
		"replicas", cfg.ClusterReplicas,
		"voter_revision", cfg.VoterRevision,
	)
	return raftops.RunRollingStepDownLeader(ctx, logger, cfg)
}
