package raftops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	defaultLeaderTransferMaxRetries = 10
	leaderElectionWaitDuration      = 5 * time.Second
)

// LeaderTransferClient is the subset of OpenBao client functionality required
// for leader transfer and voter management.
type LeaderTransferClient interface {
	ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error)
	DemoteRaftPeer(context.Context, string) error
	StepDown(context.Context) error
}

// LeaderTransferClientResolver resolves a leader-scoped client.
type LeaderTransferClientResolver func(context.Context, string) (LeaderTransferClient, error)

// LeaderTransferWaitFunc waits for a new leader URL to become available.
type LeaderTransferWaitFunc func(context.Context, logr.Logger, *ExecutorConfig, string) (string, error)

// RaftPeerDemoter demotes raft peers to non-voters.
type RaftPeerDemoter interface {
	DemoteRaftPeer(ctx context.Context, serverID string) error
}

// LeaderElectionWaitFunc waits for leader election and returns the outcome.
type LeaderElectionWaitFunc func(context.Context, *ExecutorConfig, string) LeaderElectionOutcome

// LeaderFallbackResolver resolves a leader after the election wait path times out.
type LeaderFallbackResolver func(context.Context, logr.Logger, *ExecutorConfig, string, string) (string, error)

// LeaderOnceFinder performs a single leader check without retries.
type LeaderOnceFinder func(context.Context, *ExecutorConfig, string) (string, bool)

// FindInitialLeader prefers a Green leader and falls back to Blue.
func FindInitialLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig) (string, error) {
	policy := NewLeaderSearchPolicyForRevisions(cfg.GreenRevision, cfg.BlueRevision, "Green", "Blue")
	leaderURL, err := FindLeaderWithPolicyUsing(ctx, logger, cfg, policy, FindLeader)
	if err != nil {
		return "", fmt.Errorf("failed to find initial leader: %w", err)
	}
	logger.Info("Initial leader found", "leader_url", leaderURL)
	return leaderURL, nil
}

// Each transfer attempt must authenticate against the newly observed URL.
func leaderClientResolver(cfg *ExecutorConfig, factory *openbao.ClientFactory) LeaderTransferClientResolver {
	return func(ctx context.Context, url string) (LeaderTransferClient, error) {
		client, err := newAuthenticatedClient(ctx, cfg, factory, url, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create OpenBao client: %w", err)
		}
		return client, nil
	}
}

func (policy RetryPolicy) transferAttempts() int {
	if policy.MaxAttempts <= 0 {
		return defaultLeaderTransferMaxRetries
	}
	return policy.MaxAttempts
}

// EnsureGreenLeaderBySteppingDownBlueWithFuncs returns a client only after a
// fresh Raft configuration confirms that the leader is no longer Blue. An
// election result supplies the URL for the next attempt, even on the last wait.
func EnsureGreenLeaderBySteppingDownBlueWithFuncs(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	leaderURL string,
	policy RetryPolicy,
	resolveClient LeaderTransferClientResolver,
	waitForLeader LeaderTransferWaitFunc,
) (LeaderTransferClient, error) {
	attempts := policy.transferAttempts()
	bluePrefix := fmt.Sprintf("%s-%s-", cfg.ClusterName, cfg.BlueRevision)
	for _, attempt := range AttemptOrdinals(attempts) {
		client, err := resolveClient(ctx, leaderURL)
		if err != nil {
			return nil, transferFailure("ResolveCurrentLeader", err)
		}
		config, err := client.ReadRaftConfiguration(ctx)
		if err != nil {
			return nil, transferFailure("InspectRaftConfig", err)
		}
		leaderID, isBlue := raftLeaderInfo(config, cfg)
		if leaderID == "" {
			return nil, transferFailure("InspectRaftConfig", errors.New("raft leader not found in configuration"))
		}
		log := logger.WithValues("attempt", attempt+1, "max_retries", attempts)
		if !isBlue {
			log.Info("Leader is not Blue (assumed Green), proceeding to demotion", "state", "ValidateGreenLeader")
			return client, nil
		}
		log.Info("Current leader is Blue", "leader_id", leaderID, "state", "InspectRaftConfig")
		if err := DemoteBlueVotersExceptLeader(ctx, logger, cfg, client, config, leaderID, bluePrefix); err != nil {
			return nil, transferFailure("BiasElection", err)
		}
		// A retryable step-down error may have followed a successful election.
		if classification, err := stepDownLeader(ctx, logger, client); classification == BenignErrorClassificationFatal {
			return nil, NewExecutorReasonedError(ReasonStepDownFatal, "leader transfer state StepDown failed", err)
		}
		leaderURL, err = waitForLeader(ctx, logger, cfg, leaderURL)
		if err != nil {
			return nil, transferFailure("AwaitNewLeader", err)
		}
		log.V(1).Info("Leader transfer attempt completed; validating leader on next attempt",
			"state", "ValidateGreenLeader", "next_leader_url", leaderURL)
	}

	return nil, NewExecutorReasonedError(ReasonLeaderTransferRetriesExhausted,
		fmt.Sprintf("failed to transfer leadership to Green node after %d attempts", attempts), nil)
}

func transferFailure(stage string, err error) error {
	return NewExecutorReasonedError(ReasonLeaderTransferStateFailed, "leader transfer state "+stage+" failed", err)
}

func (cfg *ExecutorConfig) isBlueServer(server portopenbao.RaftServer) bool {
	return RaftServerMatchesRevision(server.NodeID, server.Address, cfg.ClusterName, cfg.BlueRevision, cfg.blueReplicaCount())
}

// raftLeaderInfo returns the leader and whether it belongs to the
// configured Blue workload. Exact expected pod names are required because the
// original unrevisioned StatefulSet prefix also prefixes revisioned Green Pods.
func raftLeaderInfo(config *portopenbao.RaftConfigurationResponse, cfg *ExecutorConfig) (string, bool) {
	if config == nil || cfg == nil {
		return "", false
	}

	for _, server := range config.Config.Servers {
		if !server.Leader {
			continue
		}
		return server.NodeID, cfg.isBlueServer(server)
	}

	return "", false
}

// DemoteBlueVotersExceptLeader demotes non-leader Blue voters to bias a Green
// election after the step-down.
func DemoteBlueVotersExceptLeader(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	client RaftPeerDemoter,
	config *portopenbao.RaftConfigurationResponse,
	leaderID string,
	bluePrefix string,
) error {
	if client == nil || config == nil {
		return nil
	}

	for _, server := range config.Config.Servers {
		if !server.Voter || server.NodeID == leaderID {
			continue
		}
		isBlue := cfg.isBlueServer(server)
		// Retain the prefix-based contract for older direct callers that did not
		// populate BlueRevision. Production passes "<cluster>--" for an
		// unrevisioned Blue workload and therefore uses exact expected pod names.
		if cfg.BlueRevision == "" && bluePrefix != "" && bluePrefix != cfg.ClusterName+"--" {
			isBlue = strings.HasPrefix(server.NodeID, bluePrefix) || strings.Contains(server.Address, bluePrefix)
		}
		if !isBlue {
			continue
		}

		logger.Info("Demoting Blue peer before step-down to bias election", "node_id", server.NodeID)
		err := client.DemoteRaftPeer(ctx, server.NodeID)
		if err == nil {
			continue
		}
		switch classification := ClassifyDemoteError(err); classification {
		case BenignErrorClassificationBenign:
			logger.V(1).Info("Blue peer already non-voter before step-down", "node_id", server.NodeID)
		case BenignErrorClassificationRetryable:
			logger.Error(err, "Failed to demote Blue peer before step-down; continuing",
				"node_id", server.NodeID, "cluster_replicas", cfg.ClusterReplicas, "error_classification", classification)
		default:
			return NewExecutorReasonedError(ReasonDemoteFatal,
				fmt.Sprintf("failed to demote Blue peer %q before step-down", server.NodeID), err)
		}
	}

	return nil
}

func stepDownLeader(ctx context.Context, logger logr.Logger, client LeaderTransferClient) (BenignErrorClassification, error) {
	logger.Info("Stepping down Blue leader to transfer leadership to Green")
	err := client.StepDown(ctx)
	classification := ClassifyStepDownError(err)
	if err != nil {
		logger.Error(err, "Failed to step down leader", "error_classification", classification)
	}
	return classification, err
}

// WaitForNewLeaderURL waits for a new leader and falls back to leader search
// when the election wait path times out.
func WaitForNewLeaderURL(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig, previousLeaderURL string) (string, error) {
	return WaitForNewLeaderURLWithFuncs(ctx, logger, cfg, previousLeaderURL, WaitForLeaderElectionOutcome, findElectionLeader)
}

func findElectionLeader(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig, first, second string) (string, error) {
	policy := NewLeaderSearchPolicyForRevisions(first, second, "first", "second")
	return FindLeaderWithPolicyUsing(ctx, logger, cfg, policy, FindLeader)
}

// WaitForNewLeaderURLWithFuncs uses the election observation before searching both revisions.
func WaitForNewLeaderURLWithFuncs(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	previousLeaderURL string,
	waitFn LeaderElectionWaitFunc,
	fallbackFn LeaderFallbackResolver,
) (string, error) {
	logger.Info("Waiting for new leader election...")

	waitOutcome := waitFn(ctx, cfg, previousLeaderURL)
	if err := ctx.Err(); err != nil {
		code := cmp.Or(ReasonCodeFromContextError(err), ReasonContextCanceled)
		return "", NewExecutorReasonedError(code, "failed while waiting for new leader election", err)
	}
	if err := waitOutcome.WaitError; err != nil && ReasonCodeFromContextError(err) == "" {
		code := cmp.Or(ReasonCodeFromError(err), ReasonElectionTimeout)
		return "", NewExecutorReasonedError(code, "failed while waiting for new leader election", err)
	}

	logger.Info(
		"Leader election wait completed",
		"decision_path", waitOutcome.DecisionPath,
		"reason_code", waitOutcome.ReasonCode,
		"leader_url", waitOutcome.Value,
	)
	if strings.TrimSpace(waitOutcome.Value) != "" {
		switch waitOutcome.DecisionPath {
		case DecisionPathElectionObservedNewLeader:
			logger.Info("New leader found", "leader_url", waitOutcome.Value)
			return waitOutcome.Value, nil
		case DecisionPathElectionObservedSameLeader:
			logger.Info("Leader election retained previous leader; proceeding with observed leader", "leader_url", waitOutcome.Value)
			return waitOutcome.Value, nil
		}
	}

	logger.Info("Finding new leader via fallback search...")
	leaderURL, findErr := fallbackFn(ctx, logger, cfg, cfg.GreenRevision, cfg.BlueRevision)
	if findErr != nil {
		reasonCode := cmp.Or(ReasonCodeFromError(findErr), ReasonFallbackLeaderNotFound)
		return "", NewExecutorReasonedError(reasonCode, "failed to find new leader after step-down", findErr)
	}
	logger.Info("New leader found", "leader_url", leaderURL)
	return leaderURL, nil
}

// WaitForLeaderElectionOutcome waits for a new leader to emerge.
func WaitForLeaderElectionOutcome(ctx context.Context, cfg *ExecutorConfig, previousLeaderURL string) LeaderElectionOutcome {
	return WaitForLeaderElectionWithFinderAndPolicy(ctx, cfg, previousLeaderURL, RetryPolicy{}, FindLeaderOnce)
}

// WaitForLeaderElectionWithFinderAndPolicy waits for a new leader using the
// provided finder and retry policy.
func WaitForLeaderElectionWithFinderAndPolicy(
	ctx context.Context,
	cfg *ExecutorConfig,
	previousLeaderURL string,
	policy RetryPolicy,
	finder LeaderOnceFinder,
) LeaderElectionOutcome {
	if policy.AttemptInterval <= 0 {
		policy.AttemptInterval = 500 * time.Millisecond
	}
	if policy.ElectionWait <= 0 {
		policy.ElectionWait = leaderElectionWaitDuration
	}

	// A Green observation wins immediately. Only a Blue observation of the
	// previous URL must wait for the full election window.
	var leader, retained string
	err := wait.PollUntilContextTimeout(ctx, policy.AttemptInterval, policy.ElectionWait, true, func(ctx context.Context) (bool, error) {
		url, found := finder(ctx, cfg, cfg.GreenRevision)
		if !found {
			url, found = finder(ctx, cfg, cfg.BlueRevision)
			if found && url == previousLeaderURL {
				retained = url
				return false, nil
			}
		}
		leader = url
		return found, nil
	})
	if err == nil {
		return LeaderElectionOutcome{
			Value: leader, DecisionPath: DecisionPathElectionObservedNewLeader, ReasonCode: ReasonElectionNewLeaderFound,
		}
	}

	timedOut := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	if code := ReasonCodeFromContextError(err); code != "" && !timedOut {
		return LeaderElectionOutcome{
			DecisionPath: DecisionPathFromReasonCode(code), ReasonCode: code,
			WaitError: NewExecutorReasonedError(code, "leader election was interrupted", err),
		}
	}
	outcome := LeaderElectionOutcome{
		DecisionPath: DecisionPathElectionTimeout, ReasonCode: ReasonElectionTimeout,
		WaitError: NewExecutorReasonedError(ReasonElectionTimeout, "leader election did not converge within wait duration", err),
	}
	if timedOut && strings.TrimSpace(retained) != "" {
		outcome.Value = retained
		outcome.DecisionPath = DecisionPathElectionObservedSameLeader
		outcome.ReasonCode = ReasonElectionSameLeaderSeen
	}
	return outcome
}

// DemoteAllBluePods demotes all Blue peers to non-voters after leadership moves
// to Green.
func DemoteAllBluePods(ctx context.Context, logger logr.Logger, cfg *ExecutorConfig, client RaftPeerDemoter) error {
	if client == nil {
		return fmt.Errorf("client is required to demote Blue pods")
	}

	for _, i := range ReplicaOrdinals(cfg.blueReplicaCount()) {
		bluePodName := RevisionPodName(cfg.ClusterName, cfg.BlueRevision, i)
		logger.V(1).Info("Demoting Blue pod to non-voter", "pod_name", bluePodName)
		if err := client.DemoteRaftPeer(ctx, bluePodName); err != nil {
			if IsBenignDemoteError(err) {
				logger.V(1).Info("Blue pod already non-voter after leader transfer", "pod_name", bluePodName)
				continue
			}
			return fmt.Errorf("failed to demote Blue pod %q to non-voter: %w", bluePodName, err)
		}
	}
	return nil
}
