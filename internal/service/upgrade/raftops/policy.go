package raftops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ReasonPrimaryLeaderFound             = "reason_primary_leader_found"
	ReasonPrimaryLeaderNotFound          = "reason_primary_leader_not_found"
	ReasonFallbackLeaderFound            = "reason_fallback_leader_found"
	ReasonFallbackLeaderNotFound         = "reason_fallback_leader_not_found"
	ReasonElectionNewLeaderFound         = "reason_election_new_leader_found"
	ReasonElectionSameLeaderSeen         = "reason_election_same_leader_seen"
	ReasonDemoteFatal                    = "reason_demote_fatal"
	ReasonStepDownFatal                  = "reason_stepdown_fatal"
	ReasonLeaderTransferStateFailed      = "reason_leader_transfer_state_failed"
	ReasonLeaderTransferRetriesExhausted = "reason_leader_transfer_retries_exhausted"
	ReasonContextCanceled                = "reason_context_canceled"
	ReasonDeadlineExceeded               = "reason_deadline_exceeded"
	ReasonElectionTimeout                = "reason_election_timeout"
)

const (
	DecisionPathPrimarySuccess               = "primary_success"
	DecisionPathPrimaryFailedFallbackSuccess = "primary_failed_fallback_success"
	DecisionPathPrimaryFailedNoFallback      = "primary_failed_no_fallback"
	DecisionPathPrimaryFailedFallbackFailed  = "primary_failed_fallback_failed"
	DecisionPathContextCanceled              = "context_canceled"
	DecisionPathDeadlineExceeded             = "deadline_exceeded"
	DecisionPathElectionTimeout              = "election_timeout"
	DecisionPathElectionObservedNewLeader    = "election_observed_new_leader"
	DecisionPathElectionObservedSameLeader   = "election_observed_same_leader"
)

// LeaderSearchPolicy configures how a leader search falls back.
type LeaderSearchPolicy struct {
	PrimaryRevision  string
	FallbackRevision string
	PrimaryLabel     string
	FallbackLabel    string
	AllowFallback    bool
}

// RetryPolicy configures retries for executor-side operations.
type RetryPolicy struct {
	MaxAttempts     int
	AttemptInterval time.Duration
	ElectionWait    time.Duration
}

func waitRetryInterval(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return nil
	}

	timer := time.NewTimer(interval)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// BenignErrorClassification determines whether an error should be treated as
// benign, retryable, or fatal.
type BenignErrorClassification string

const (
	BenignErrorClassificationBenign    BenignErrorClassification = "benign"
	BenignErrorClassificationRetryable BenignErrorClassification = "retryable"
	BenignErrorClassificationFatal     BenignErrorClassification = "fatal"
)

// LeaderSearchOutcome captures the result of a policy-driven leader search.
type LeaderSearchOutcome struct {
	Value         string
	DecisionPath  string
	ReasonCode    string
	AttemptsUsed  int
	PrimaryError  error
	FallbackError error
}

// LeaderElectionOutcome captures the outcome of waiting for leader election.
type LeaderElectionOutcome struct {
	Value        string
	DecisionPath string
	ReasonCode   string
	WaitError    error
}

type executorReasonedError struct {
	ReasonCode string
	Message    string
	Err        error
}

func (e *executorReasonedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return e.Message
	}
	if e.Message == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s: %v", e.Message, e.Err)
}

func (e *executorReasonedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewExecutorReasonedError annotates an executor-side error with a reason code.
func NewExecutorReasonedError(reasonCode string, message string, err error) error {
	return &executorReasonedError{
		ReasonCode: reasonCode,
		Message:    message,
		Err:        err,
	}
}

// ReasonCodeFromError extracts the executor reason code when present.
func ReasonCodeFromError(err error) string {
	var reasoned *executorReasonedError
	if errors.As(err, &reasoned) {
		return reasoned.ReasonCode
	}
	return ""
}

// ReasonCodeFromContextError maps context cancellation errors to reason codes.
func ReasonCodeFromContextError(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return ReasonContextCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ReasonDeadlineExceeded
	default:
		return ""
	}
}

// DecisionPathFromReasonCode maps reason codes back to leader search decision
// paths for logging and tests.
func DecisionPathFromReasonCode(reasonCode string) string {
	switch reasonCode {
	case ReasonContextCanceled:
		return DecisionPathContextCanceled
	case ReasonDeadlineExceeded:
		return DecisionPathDeadlineExceeded
	case ReasonElectionTimeout:
		return DecisionPathElectionTimeout
	default:
		return DecisionPathPrimaryFailedFallbackFailed
	}
}

// NewLeaderSearchPolicy treats an empty fallback as an omitted revision.
func NewLeaderSearchPolicy(primaryRevision, fallbackRevision, primaryLabel, fallbackLabel string) LeaderSearchPolicy {
	policy := NewLeaderSearchPolicyForRevisions(primaryRevision, fallbackRevision, primaryLabel, fallbackLabel)
	policy.AllowFallback = policy.AllowFallback && strings.TrimSpace(fallbackRevision) != ""
	return policy
}

// NewLeaderSearchPolicyForRevisions names two workloads. An empty revision
// identifies the original StatefulSet and is a valid fallback.
func NewLeaderSearchPolicyForRevisions(primaryRevision, fallbackRevision, primaryLabel, fallbackLabel string) LeaderSearchPolicy {
	return LeaderSearchPolicy{
		PrimaryRevision: primaryRevision, FallbackRevision: fallbackRevision,
		PrimaryLabel: primaryLabel, FallbackLabel: fallbackLabel,
		AllowFallback: fallbackRevision != primaryRevision,
	}
}

// MaxLeaderSearchAttempts returns the number of revision scans a policy allows.
func MaxLeaderSearchAttempts(policy LeaderSearchPolicy) int {
	if policy.AllowFallback {
		return 2
	}
	return 1
}

// LeaderFinder finds a leader URL for the given revision.
type LeaderFinder func(context.Context, *ExecutorConfig, string) (string, error)

// ResolveLeaderWithPolicyUsing resolves a leader using the provided search
// policy and finder implementation.
func ResolveLeaderWithPolicyUsing(
	ctx context.Context,
	cfg *ExecutorConfig,
	policy LeaderSearchPolicy,
	finder LeaderFinder,
) LeaderSearchOutcome {
	outcome := LeaderSearchOutcome{AttemptsUsed: 1}
	url, err := finder(ctx, cfg, policy.PrimaryRevision)
	if err == nil {
		outcome.Value = url
		outcome.DecisionPath, outcome.ReasonCode = DecisionPathPrimarySuccess, ReasonPrimaryLeaderFound
		return outcome
	}
	outcome.PrimaryError = err
	outcome.DecisionPath, outcome.ReasonCode = DecisionPathPrimaryFailedNoFallback, ReasonPrimaryLeaderNotFound
	if policy.AllowFallback {
		outcome.AttemptsUsed++
		url, err = finder(ctx, cfg, policy.FallbackRevision)
		if err == nil {
			outcome.Value = url
			outcome.DecisionPath, outcome.ReasonCode = DecisionPathPrimaryFailedFallbackSuccess, ReasonFallbackLeaderFound
			return outcome
		}
		outcome.FallbackError = err
		outcome.DecisionPath, outcome.ReasonCode = DecisionPathPrimaryFailedFallbackFailed, ReasonFallbackLeaderNotFound
	}
	// The last attempted revision supplies the final failure classification.
	if code := ReasonCodeFromContextError(err); code != "" {
		outcome.DecisionPath, outcome.ReasonCode = DecisionPathFromReasonCode(code), code
	}
	return outcome
}
