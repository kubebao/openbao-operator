package raftops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

const (
	leaderSearchAttempts = 10
	leaderSearchInterval = 2 * time.Second
	electionPollInterval = 500 * time.Millisecond
	electionWait         = 5 * time.Second
)

type leaderProbe func(context.Context, string) (bool, error)

func (cfg *ExecutorConfig) voterSetName() string {
	if cfg.VoterRevision != "" {
		return cfg.ClusterName + "-" + cfg.VoterRevision
	}
	return cfg.ClusterName
}

// ValidateStepDownPod limits a transfer to a canonical ordinal in the captured pool.
func ValidateStepDownPod(setName, podName string, replicas int32) error {
	ordinal, ok := resourceidentity.StatefulSetPodOrdinal(setName, podName)
	if !ok || ordinal >= int64(replicas) {
		return fmt.Errorf("invalid step-down Pod %q for voter StatefulSet %s with %d replicas", podName, setName, replicas)
	}
	return nil
}

// scanLeader uses only the StatefulSet and population captured by the Job.
// A revisioned pool must never fall back to the original StatefulSet.
func (cfg *ExecutorConfig) scanLeader(ctx context.Context, probe leaderProbe) string {
	name := cfg.voterSetName()
	for ordinal := range cfg.ClusterReplicas {
		if ctx.Err() != nil {
			break
		}
		pod := fmt.Sprintf("%s-%d", name, ordinal)
		url := ClusterPodURLForService(cfg.ClusterNamespace, cfg.ClusterName, pod)
		if leader, err := probe(ctx, url); err == nil && leader {
			return url
		}
	}
	return ""
}

func (cfg *ExecutorConfig) findLeader(ctx context.Context, probe leaderProbe) (string, error) {
	for range leaderSearchAttempts {
		url := cfg.scanLeader(ctx, probe)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if url != "" {
			return url, nil
		}
		// The full search waits even after the last miss.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(leaderSearchInterval):
		}
	}
	return "", fmt.Errorf("no leader found among %d pods", cfg.ClusterReplicas)
}

func (cfg *ExecutorConfig) waitForNewLeader(ctx context.Context, previous string, probe leaderProbe) (string, error) {
	var next string
	err := wait.PollUntilContextTimeout(ctx, electionPollInterval, electionWait, true, func(poll context.Context) (bool, error) {
		next = cfg.scanLeader(poll, probe)
		return next != "" && next != previous, poll.Err()
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// Confirm the current leader before retrying, even if the previous
		// leader was visible early in the election window.
		return cfg.findLeader(ctx, probe)
	}
	if err != nil {
		return "", err
	}
	return next, nil
}
