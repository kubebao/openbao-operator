package raftops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// RunRollingStepDownLeader steps down the current cluster leader.
func RunRollingStepDownLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	factory, cleanup, err := NewOpenBaoClientFactory(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	return runRollingStepDownLeaderWithFuncs(ctx, logger, cfg, RetryPolicy{}, FindLeader,
		leaderClientResolver(cfg, factory), WaitForNewLeaderURL)
}

func runRollingStepDownLeaderWithFuncs(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	policy RetryPolicy,
	findLeader LeaderFinder,
	resolveClient LeaderTransferClientResolver,
	waitForLeader LeaderTransferWaitFunc,
) error {
	attempts := policy.transferAttempts()

	for attempt := range attempts {
		log := logger.WithValues("attempt", attempt+1, "max_attempts", attempts)

		leaderURL, err := findLeader(ctx, cfg, cfg.BlueRevision)
		if err != nil {
			return fmt.Errorf("failed to find leader: %w", err)
		}
		log.Info("Leader found", "leader_url", leaderURL)

		client, err := resolveClient(ctx, leaderURL)
		if err != nil {
			return err
		}

		log.Info("Stepping down leader")
		classification, err := stepDownLeader(ctx, logger, client)
		if err != nil {
			if classification == BenignErrorClassificationFatal {
				return fmt.Errorf("failed to step down leader: %w", err)
			}
			log.Info("Retryable leader step-down error observed; retrying", "error", err.Error())
			continue
		}

		nextLeaderURL, err := waitForLeader(ctx, logger, cfg, leaderURL)
		if err != nil {
			return fmt.Errorf("failed to wait for a new leader after step-down: %w", err)
		}
		if strings.TrimSpace(nextLeaderURL) == "" {
			log.Info("Leader transfer did not surface a leader URL yet; retrying step-down")
			continue
		}
		if nextLeaderURL == leaderURL {
			log.Info("Leader transferred back to the same node after step-down; retrying", "leader_url", leaderURL)
			continue
		}

		log.Info("Leader transferred successfully", "previous_leader_url", leaderURL, "new_leader_url", nextLeaderURL)
		return nil
	}

	return fmt.Errorf("leader step-down did not transfer leadership after %d attempts", attempts)
}

func findBlueLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) (string, error) {
	url, err := FindLeader(ctx, cfg, cfg.BlueRevision)
	if err != nil {
		return "", fmt.Errorf("failed to find Blue leader: %w", err)
	}
	logger.Info("Blue leader found", "blue_leader_url", url)
	return url, nil
}

func openBlueLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) (*openbao.Client, func(), error) {
	url, err := findBlueLeader(ctx, logger, cfg)
	if err != nil {
		return nil, nil, err
	}
	client, cleanup, err := openLeaderClient(ctx, cfg, url)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create OpenBao client: %w", err)
	}
	return client, cleanup, nil
}

// RunBlueGreenJoinGreenNonVoters joins Green peers as non-voters under the Blue
// leader.
func RunBlueGreenJoinGreenNonVoters(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	blueLeaderURL, err := findBlueLeader(ctx, logger, cfg)
	if err != nil {
		return err
	}
	factory, cleanup, err := NewOpenBaoClientFactory(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	token, err := loginJWTIfStandard(ctx, cfg, factory, blueLeaderURL)
	if err != nil {
		return fmt.Errorf("failed to authenticate: %w", err)
	}

	for i := range cfg.ClusterReplicas {
		greenPodURL := PodURL(cfg, cfg.GreenRevision, i)
		logger.V(1).Info("Joining Green pod as non-voter", "green_pod_url", greenPodURL)
		client, err := newAuthenticatedClient(ctx, cfg, factory, greenPodURL, token)
		if err != nil {
			return fmt.Errorf("failed to create client for Green pod %q: %w", greenPodURL, err)
		}
		if err := client.JoinRaftCluster(ctx, blueLeaderURL, true, true); err != nil {
			if ClassifyJoinError(err) == BenignErrorClassificationBenign {
				logger.V(1).Info("Join reported benign error; continuing", "green_pod_url", greenPodURL, "error", err.Error())
				continue
			}
			return fmt.Errorf("failed to join Green pod %q as non-voter: %w", greenPodURL, err)
		}
	}

	logger.Info("All Green pods joined as non-voters")
	return nil
}

// RunBlueGreenWaitGreenSynced waits until Green peers are present and, when
// possible, sufficiently replicated.
func RunBlueGreenWaitGreenSynced(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	client, cleanup, err := openBlueLeader(ctx, logger, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	// Probe support separately. A supported endpoint must return a fresh
	// observation for the first sync evaluation.
	if _, err := client.ReadRaftAutopilotState(ctx); err != nil {
		if !errors.Is(err, openbao.ErrAutopilotNotAvailable) {
			return fmt.Errorf("failed to read raft autopilot state: %w", err)
		}
		return checkGreenPresence(ctx, logger, cfg, client)
	}

	nextProgressLog := time.Now()
	for {
		state, err := client.ReadRaftAutopilotState(ctx)
		if err != nil {
			return fmt.Errorf("failed to read raft autopilot state: %w", err)
		}

		targetIndex, ok := RaftAutopilotLeaderLastIndex(state)
		if !ok {
			targetIndex = RaftAutopilotMaxLastIndex(state)
			logger.V(1).Info(
				"Unable to determine Raft leader index from autopilot state; using max last index",
				"leader_hint", state.Leader,
				"target_index", targetIndex,
			)
		}

		evaluation := EvaluateGreenSyncFromAutopilot(cfg, state, targetIndex)
		for _, missingPodName := range evaluation.MissingPods {
			logger.V(1).Info("Green pod not found in autopilot state", "expected_pod_name", missingPodName)
		}
		for _, unhealthyServer := range evaluation.UnhealthyServers {
			logger.V(1).Info(
				"Green pod is not healthy in autopilot (expected for non-voters syncing)",
				"pod_name", unhealthyServer.PodName,
				"healthy", unhealthyServer.Server.Healthy,
				"status", unhealthyServer.Server.Status,
				"last_index", unhealthyServer.Server.LastIndex,
			)
		}

		if evaluation.AllSynced {
			logger.Info("Green pods are synced", "target_index", targetIndex, "sync_threshold", cfg.SyncThreshold)
			return nil
		}

		if time.Now().After(nextProgressLog) {
			logger.Info(
				"Waiting for Green sync",
				"target_index", targetIndex,
				"max_delta", evaluation.MaxDelta,
				"sync_threshold", cfg.SyncThreshold,
				"missing_green", evaluation.MissingGreen,
				"unhealthy_green", evaluation.UnhealthyGreen,
				"autopilot_servers", AutopilotServerDebugNames(state),
			)
			nextProgressLog = time.Now().Add(10 * time.Second)
		}

		if err := waitRetryInterval(ctx, 2*time.Second); err != nil {
			return fmt.Errorf("timed out waiting for Green sync: %w", err)
		}
	}
}

// Without the Autopilot endpoint the executor can verify only peer presence.
func checkGreenPresence(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig, client raftConfigurationReader) error {
	logger.Info("Raft Autopilot state endpoint not available; falling back to raft configuration presence checks")
	peers, err := cfg.readPeers(ctx, client)
	if err != nil {
		return err
	}
	if missing := int(cfg.ClusterReplicas) - len(peers.green); missing > 0 {
		return fmt.Errorf("green pods are missing from raft configuration: missing=%d", missing)
	}
	logger.Info("Green pods are present in raft configuration; proceeding without sync verification")
	return nil
}

// RunBlueGreenRepairConsensus enforces Blue voters and Green non-voters during
// rollback repair.
func RunBlueGreenRepairConsensus(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	if cfg.GreenRevision == "" {
		return fmt.Errorf("green revision is required for consensus repair")
	}

	leaderURL, err := FindPreferredLeaderWithFallback(
		ctx,
		logger,
		cfg,
		cfg.BlueRevision,
		cfg.GreenRevision,
		"Blue",
		"Green",
	)
	if err != nil {
		return fmt.Errorf("failed to find leader for consensus repair: %w", err)
	}
	logger.Info("Leader found for consensus repair", "leader_url", leaderURL)

	client, cleanup, err := openLeaderClient(ctx, cfg, leaderURL)
	if err != nil {
		return fmt.Errorf("failed to create OpenBao client for consensus repair: %w", err)
	}
	defer cleanup()

	return repairBlueGreenConsensus(ctx, logger, cfg, client, promotionVerificationPolicy())
}

type consensusRepairClient interface {
	raftPeerPromoter
	RaftPeerDemoter
}

// repairBlueGreenConsensus promotes Blue peers and demotes Green peers. It refuses
// to change membership unless the Blue peers still in the Raft configuration can
// form a quorum, because demoting Green would otherwise leave no working majority.
func repairBlueGreenConsensus(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	client consensusRepairClient,
	promotePolicy RetryPolicy,
) error {
	peers, err := cfg.readPeers(ctx, client)
	if err != nil {
		return err
	}
	replicas := cfg.blueReplicaCount()
	if required := max(1, int(replicas)/2+1); len(peers.blue) < required {
		return fmt.Errorf("refusing consensus repair: %d Blue peers remain in the Raft configuration, need %d of %d for quorum", len(peers.blue), required, replicas)
	}
	if err := promoteVoters(ctx, logger, client, peers.blue, promotePolicy); err != nil {
		return err
	}
	// A promotion can race with a changed configuration. Validate all
	// identities and the restored Blue majority on the read before demotion.
	peers, err = cfg.readPeers(ctx, client)
	if err != nil {
		return err
	}
	if voterCount(peers.blue) <= int(replicas)/2 {
		return fmt.Errorf("waiting for a Blue voting quorum before demoting Green")
	}
	return demoteVoters(ctx, logger, client, peers.green)
}

func promoteVoters(ctx context.Context, logger logr.Logger, client raftPeerPromoter, servers []portopenbao.RaftMember, policy RetryPolicy) error {
	for _, server := range servers {
		if server.Voter {
			continue
		}
		logger.Info("Promoting Raft peer to voter", "node_id", server.ID)
		if _, err := promoteRaftPeerAndVerify(ctx, client, server.ID, policy); err != nil {
			return fmt.Errorf("promote Raft peer %q: %w", server.ID, err)
		}
	}
	return nil
}

func demoteVoters(ctx context.Context, logger logr.Logger, client RaftPeerDemoter, servers []portopenbao.RaftMember) error {
	for _, server := range servers {
		if !server.Voter {
			continue
		}
		logger.Info("Demoting Raft voter", "node_id", server.ID)
		if err := client.DemoteRaftPeer(ctx, server.ID); err != nil && !IsBenignDemoteError(err) {
			return fmt.Errorf("demote Raft peer %q: %w", server.ID, err)
		}
	}
	return nil
}

// RunBlueGreenPromoteGreenVoters promotes Green peers to voters under the Blue
// leader.
func RunBlueGreenPromoteGreenVoters(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	client, cleanup, err := openBlueLeader(ctx, logger, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	peers, err := cfg.readPeers(ctx, client)
	if err != nil {
		return err
	}
	if len(peers.green) != int(cfg.ClusterReplicas) {
		return fmt.Errorf("waiting for all %d Green peers before promotion", cfg.ClusterReplicas)
	}
	return promoteVoters(ctx, logger, client, peers.green, promotionVerificationPolicy())
}

// RunBlueGreenDemoteBlueNonVotersStepDown transfers leadership to Green and
// demotes Blue peers.
func RunBlueGreenDemoteBlueNonVotersStepDown(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	leaderURL, err := FindInitialLeader(ctx, logger, cfg)
	if err != nil {
		return err
	}

	factory, cleanup, err := NewOpenBaoClientFactory(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	client, err := EnsureGreenLeaderBySteppingDownBlueWithFuncs(ctx, logger, cfg, leaderURL, RetryPolicy{},
		leaderClientResolver(cfg, factory), WaitForNewLeaderURL)
	if err != nil {
		return err
	}

	if err := DemoteAllBluePods(ctx, logger, cfg, client); err != nil {
		return err
	}

	logger.Info("Blue pods demoted to non-voters")
	return nil
}

// RunBlueGreenRemoveBluePeers removes Blue peers after cutover.
func RunBlueGreenRemoveBluePeers(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	return cfg.retirePeers(ctx, logger, cfg.BlueRevision, cfg.GreenRevision)
}

// RunBlueGreenRemoveGreenPeers removes Green peers during rollback cleanup.
func RunBlueGreenRemoveGreenPeers(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) error {
	return cfg.retirePeers(ctx, logger, cfg.GreenRevision, cfg.BlueRevision)
}

func (cfg *ExecutorConfig) retirePeers(ctx context.Context, logger logr.Logger, revisionToRemove, survivor string) error {
	policy := NewLeaderSearchPolicyForRevisions(survivor, revisionToRemove, "preferred", "fallback")
	leaderURL, err := FindLeaderWithPolicyUsing(ctx, logger, cfg, policy, FindLeader)
	if err != nil {
		return fmt.Errorf("failed to find leader: %w", err)
	}
	logger.Info("Leader found", "leader_url", leaderURL, "target_revision", revisionToRemove)

	client, cleanup, err := openLeaderClient(ctx, cfg, leaderURL)
	if err != nil {
		return fmt.Errorf("failed to create OpenBao client: %w", err)
	}
	defer cleanup()

	return cfg.removePeers(ctx, logger, revisionToRemove, client)
}

func (cfg *ExecutorConfig) removePeers(ctx context.Context, logger logr.Logger, revision string, client interface {
	raftConfigurationReader
	RemoveRaftPeer(context.Context, string) error
}) error {
	peers, err := cfg.readPeers(ctx, client)
	if err != nil {
		return err
	}
	servers := peers.blue
	switch revision {
	case cfg.GreenRevision:
		servers = peers.green
	case cfg.BlueRevision:
	default:
		return fmt.Errorf("unknown Raft revision to remove")
	}
	// Validate the full retirement set before removing the first peer.
	if peers.blueLeader == (revision == cfg.BlueRevision) {
		return fmt.Errorf("waiting for leadership in the surviving revision")
	}
	for _, server := range servers {
		if server.Voter {
			return fmt.Errorf("waiting for %q to leave the voter set", server.ID)
		}
	}
	for _, server := range servers {
		logger.Info("Removing Raft peer", "revision", revision, "node_id", server.ID)
		if err := client.RemoveRaftPeer(ctx, server.ID); err != nil {
			return fmt.Errorf("failed to remove Raft peer %q: %w", server.ID, err)
		}
	}
	return nil
}
