package raftops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const (
	defaultLeaderSearchMaxAttempts  = 10
	defaultLeaderSearchWaitInterval = 2 * time.Second
)

// An action that uses one leader owns its client manager until it finishes.
// During a transfer, all observed URLs share a factory.
func openLeaderClient(ctx context.Context, cfg *ExecutorConfig, url string) (*openbao.Client, func(), error) {
	factory, cleanup, err := NewOpenBaoClientFactory(cfg)
	if err != nil {
		return nil, nil, err
	}
	client, err := newAuthenticatedClient(ctx, cfg, factory, url, "")
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return client, cleanup, nil
}

// loginJWTIfStandard returns a client token only when the standard JWT auth
// strategy is configured. Inline auth does not mint a reusable token.
func loginJWTIfStandard(ctx context.Context, cfg *ExecutorConfig, factory *openbao.ClientFactory, baseURL string) (string, error) {
	if factory == nil {
		return "", fmt.Errorf("OpenBao client factory is required")
	}
	strategy, err := portopenbao.NormalizeJWTAuthStrategy(cfg.JWTAuthStrategy)
	if err != nil {
		return "", err
	}
	if strategy == portopenbao.JWTAuthStrategyInline {
		return "", nil
	}
	return factory.LoginJWT(ctx, baseURL, cfg.JWTAuthRole, cfg.JWTToken)
}

// newAuthenticatedClient constructs an OpenBao client from the
// configured strategy, optionally reusing a standard JWT login token.
func newAuthenticatedClient(
	ctx context.Context,
	cfg *ExecutorConfig,
	factory *openbao.ClientFactory,
	baseURL string,
	standardToken string,
) (*openbao.Client, error) {
	if factory == nil {
		return nil, fmt.Errorf("OpenBao client factory is required")
	}
	strategy, err := portopenbao.NormalizeJWTAuthStrategy(cfg.JWTAuthStrategy)
	if err != nil {
		return nil, err
	}
	if strategy == portopenbao.JWTAuthStrategyInline {
		return factory.NewWithInlineJWT(baseURL, cfg.JWTAuthRole, cfg.JWTToken)
	}

	token := strings.TrimSpace(standardToken)
	if token == "" {
		token, err = factory.LoginJWT(ctx, baseURL, cfg.JWTAuthRole, cfg.JWTToken)
		if err != nil {
			return nil, fmt.Errorf("failed to authenticate: %w", err)
		}
	}
	return factory.NewWithToken(baseURL, token)
}

// FindLeader searches a revision with the executor's full retry budget.
func FindLeader(ctx context.Context, cfg *ExecutorConfig, revision string) (string, error) {
	return findLeader(ctx, cfg, revision, RetryPolicy{
		MaxAttempts: defaultLeaderSearchMaxAttempts, AttemptInterval: defaultLeaderSearchWaitInterval,
	})
}

// FindLeaderOnce scans the revision once. The election poll owns the delay.
func FindLeaderOnce(ctx context.Context, cfg *ExecutorConfig, revision string) (string, bool) {
	url, err := findLeader(ctx, cfg, revision, RetryPolicy{MaxAttempts: 1})
	return url, err == nil
}

func findLeader(ctx context.Context, cfg *ExecutorConfig, revision string, policy RetryPolicy) (string, error) {
	factory, cleanup, err := NewOpenBaoClientFactory(cfg)
	if err != nil {
		return "", err
	}
	defer cleanup()

	return searchRevision(ctx, cfg, revision, policy, func(ctx context.Context, url string) bool {
		client, err := factory.New(url)
		if err != nil {
			return false
		}
		leader, err := client.IsLeader(ctx)
		return err == nil && leader
	})
}

// The accepted Blue population can differ from the requested Green population.
func (cfg *ExecutorConfig) revisionReplicas(revision string) int32 {
	if revision == cfg.BlueRevision {
		return cfg.blueReplicaCount()
	}
	return cfg.ClusterReplicas
}

func searchRevision(
	ctx context.Context, cfg *ExecutorConfig, revision string, policy RetryPolicy, isLeader func(context.Context, string) bool,
) (string, error) {
	policy = NormalizeRetryPolicy(policy)
	for range policy.MaxAttempts {
		for ordinal := range cfg.revisionReplicas(revision) {
			url := PodURL(cfg, revision, ordinal)
			if isLeader(ctx, url) {
				return url, nil
			}
		}

		// The full search waits even after the last miss. A single election
		// scan uses a zero interval and never waits here.
		if err := waitRetryInterval(ctx, policy.AttemptInterval); err != nil {
			code := cmp.Or(ReasonCodeFromContextError(err), ReasonContextCanceled)
			return "", NewExecutorReasonedError(code, "context cancelled while finding leader", err)
		}
	}
	return "", NewExecutorReasonedError(ReasonPrimaryLeaderNotFound, fmt.Sprintf("no leader found among %d pods", cfg.ClusterReplicas), nil)
}

// NormalizeRetryPolicy gives every scan or verification at least one attempt.
func NormalizeRetryPolicy(policy RetryPolicy) RetryPolicy {
	policy.MaxAttempts = max(1, policy.MaxAttempts)
	policy.AttemptInterval = max(0, policy.AttemptInterval)
	return policy
}

// FindPreferredLeaderWithFallback omits the fallback when its revision is blank.
func FindPreferredLeaderWithFallback(
	ctx context.Context, logger logr.Logger, cfg *ExecutorConfig,
	preferredRevision, fallbackRevision, preferredLabel, fallbackLabel string,
) (string, error) {
	policy := NewLeaderSearchPolicy(preferredRevision, fallbackRevision, preferredLabel, fallbackLabel)
	return FindLeaderWithPolicyUsing(ctx, logger, cfg, policy, FindLeader)
}

// FindLeaderWithPolicyUsing resolves a leader using a custom finder.
func FindLeaderWithPolicyUsing(
	ctx context.Context,
	logger logr.Logger,
	cfg *ExecutorConfig,
	policy LeaderSearchPolicy,
	finder LeaderFinder,
) (string, error) {
	outcome := ResolveLeaderWithPolicyUsing(ctx, cfg, policy, finder)
	logger.Info(
		"Leader search completed",
		"decision_path", outcome.DecisionPath,
		"reason_code", outcome.ReasonCode,
		"attempt", outcome.AttemptsUsed,
		"max_attempts", MaxLeaderSearchAttempts(policy),
		"primary_revision", policy.PrimaryRevision,
		"fallback_revision", policy.FallbackRevision,
	)
	if outcome.Value != "" {
		return outcome.Value, nil
	}

	if policy.AllowFallback {
		logger.Info(
			fmt.Sprintf("Failed to find leader among %s pods, checking %s pods", policy.PrimaryLabel, policy.FallbackLabel),
			"error", outcome.PrimaryError,
			"decision_path", outcome.DecisionPath,
			"reason_code", outcome.ReasonCode,
		)
		return "", NewExecutorReasonedError(
			outcome.ReasonCode,
			fmt.Sprintf("failed to find leader (checked %s and %s)", policy.PrimaryLabel, policy.FallbackLabel),
			outcome.FallbackError,
		)
	}

	return "", NewExecutorReasonedError(
		outcome.ReasonCode,
		fmt.Sprintf("failed to find leader among %s pods", policy.PrimaryLabel),
		outcome.PrimaryError,
	)
}

// PodURL returns the per-pod OpenBao API URL for the given revision and ordinal.
func PodURL(cfg *ExecutorConfig, revision string, ordinal int32) string {
	podName := RevisionPodName(cfg.ClusterName, revision, ordinal)
	return ClusterPodURLForService(cfg.ClusterNamespace, cfg.ClusterName, podName)
}

// RevisionPodName returns the expected pod name for the revision and ordinal.
func RevisionPodName(clusterName string, revision string, ordinal int32) string {
	if revision == "" {
		return fmt.Sprintf("%s-%d", clusterName, ordinal)
	}
	return fmt.Sprintf("%s-%s-%d", clusterName, revision, ordinal)
}

// RaftServerMatchesRevision reports whether a server belongs to the given revision.
func RaftServerMatchesRevision(nodeID string, address string, clusterName string, revision string, replicas int32) bool {
	if !strings.Contains(address, "://") {
		address = "tcp://" + address
	}
	hostPod := ""
	if endpoint, err := neturl.Parse(address); err == nil {
		hostPod, _, _ = strings.Cut(endpoint.Hostname(), ".")
	}
	for i := range replicas {
		podName := RevisionPodName(clusterName, revision, i)
		if nodeID == podName || hostPod == podName {
			return true
		}
	}
	return false
}

// ReplicaOrdinals expands a replica count into ordinal indexes.
func ReplicaOrdinals(replicas int32) []int32 {
	if replicas <= 0 {
		return nil
	}
	ordinals := make([]int32, 0, replicas)
	for i := int32(0); i < replicas; i++ {
		ordinals = append(ordinals, i)
	}
	return ordinals
}

// AttemptOrdinals expands an attempt count into indexes.
func AttemptOrdinals(maxAttempts int) []int {
	if maxAttempts <= 0 {
		return nil
	}
	ordinals := make([]int, 0, maxAttempts)
	for i := 0; i < maxAttempts; i++ {
		ordinals = append(ordinals, i)
	}
	return ordinals
}

// IsBenignJoinError reports whether a join failure is a harmless already-joined
// condition.
func IsBenignJoinError(err error) bool {
	return errors.Is(err, portopenbao.ErrAlreadyJoined)
}

// ClassifyJoinError classifies a join failure.
func ClassifyJoinError(err error) BenignErrorClassification {
	if err == nil || IsBenignJoinError(err) {
		return BenignErrorClassificationBenign
	}
	return BenignErrorClassificationFatal
}

// IsBenignDemoteError reports whether a demote failure is a harmless
// already-non-voter condition.
func IsBenignDemoteError(err error) bool {
	return errors.Is(err, portopenbao.ErrAlreadyNonVoter)
}

// ClassifyDemoteError classifies a demote failure.
func ClassifyDemoteError(err error) BenignErrorClassification {
	// Demotion also succeeds if the peer is already a non-voter.
	if IsBenignDemoteError(err) {
		return BenignErrorClassificationBenign
	}
	return ClassifyStepDownError(err)
}

// ClassifyStepDownError classifies a step-down failure.
func ClassifyStepDownError(err error) BenignErrorClassification {
	if err == nil {
		return BenignErrorClassificationBenign
	}

	if portopenbao.IsStatus(err, http.StatusUnauthorized) || portopenbao.IsStatus(err, http.StatusForbidden) {
		return BenignErrorClassificationFatal
	}

	return BenignErrorClassificationRetryable
}

// NewOpenBaoClientFactory constructs a client factory for executor-side pod
// coordination.
func NewOpenBaoClientFactory(cfg *ExecutorConfig) (*openbao.ClientFactory, func(), error) {
	if cfg == nil {
		return nil, nil, fmt.Errorf("config is required")
	}

	key := cfg.ClusterNamespace + "/" + cfg.ClusterName
	mgr := openbao.NewClientManager(portopenbao.ClientConfig{
		ClusterKey:                     key,
		CACert:                         cfg.TLSCACert,
		TLSServerName:                  cfg.TLSServerName,
		RateLimitQPS:                   cfg.ClientQPS,
		RateLimitBurst:                 cfg.ClientBurst,
		CircuitBreakerFailureThreshold: cfg.ClientCircuitBreakerFailureThreshold,
		CircuitBreakerOpenDuration:     cfg.ClientCircuitBreakerOpenDuration,
		JWTAuthStrategy:                cfg.JWTAuthStrategy,
	})

	factory := mgr.FactoryFor(key, cfg.TLSCACert)
	return factory, mgr.Close, nil
}
