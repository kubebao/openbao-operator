package raftops

import (
	"context"
	"fmt"
	"time"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

type raftPeerPromoter interface {
	raftConfigurationReader
	PromoteRaftPeer(context.Context, string) error
}

type raftConfigurationReader interface {
	ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error)
}

func promotionVerificationPolicy() RetryPolicy {
	return RetryPolicy{MaxAttempts: 60, AttemptInterval: time.Second}
}

func promoteRaftPeerAndVerify(
	ctx context.Context,
	client raftPeerPromoter,
	serverID string,
	policy RetryPolicy,
) (bool, error) {
	promoteErr := client.PromoteRaftPeer(ctx, serverID)

	isVoter, verifyErr := waitForRaftServerVoter(ctx, client, serverID, policy)
	if verifyErr == nil && isVoter {
		// The observed vote also resolves an ambiguous promotion response.
		return promoteErr != nil, nil
	}

	if promoteErr != nil {
		if verifyErr != nil {
			return false, fmt.Errorf("%w; failed to verify raft voter state after promote error: %v", promoteErr, verifyErr)
		}

		return false, promoteErr
	}

	if verifyErr != nil {
		return false, fmt.Errorf("failed to verify raft voter state after promote request: %w", verifyErr)
	}

	return false, fmt.Errorf("raft server %q did not become a voter after promote request", serverID)
}

func waitForRaftServerVoter(ctx context.Context, client raftConfigurationReader, serverID string, policy RetryPolicy) (bool, error) {
	policy = NormalizeRetryPolicy(policy)

	var lastErr error
	for attempt := 1; ; attempt++ {
		voter, err := raftServerIsVoter(ctx, client, serverID)
		if voter || attempt >= policy.MaxAttempts {
			return voter, err
		}
		// Only the final read determines exhaustion. Retain the latest
		// failure for diagnostics if the wait itself is interrupted.
		if err != nil {
			lastErr = err
		}
		if waitErr := waitRetryInterval(ctx, policy.AttemptInterval); waitErr != nil {
			if lastErr != nil {
				return false, fmt.Errorf("%v; %w", lastErr, waitErr)
			}
			return false, waitErr
		}
	}
}

func raftServerIsVoter(ctx context.Context, client raftConfigurationReader, serverID string) (bool, error) {
	config, err := client.ReadRaftConfiguration(ctx)
	if err != nil {
		return false, err
	}
	if config == nil {
		return false, nil
	}

	for _, server := range config.Config.Servers {
		if server.NodeID == serverID {
			return server.Voter, nil
		}
	}

	return false, nil
}
