package bluegreen

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const defaultMaxJobFailures int32 = 5

// Match the CRD defaults for omitted settings. Preserve false values in
// a supplied policy, including when all automatic recovery is disabled.
func rollbackSettings(spec *openbaov1alpha1.UpgradeConfig) (openbaov1alpha1.AutoRollbackConfig, int32) {
	cfg := openbaov1alpha1.AutoRollbackConfig{Enabled: true, OnJobFailure: true, OnValidationFailure: true}
	limit := defaultMaxJobFailures
	if spec == nil || spec.BlueGreen == nil {
		return cfg, limit
	}
	if auto := spec.BlueGreen.AutoRollback; auto != nil {
		cfg = *auto
	}
	if maxFailures := spec.BlueGreen.MaxJobFailures; maxFailures != nil && *maxFailures > 0 {
		limit = *maxFailures
	}
	return cfg, limit
}

type executorJobStep struct {
	Completed bool
	JobUID    types.UID
	Outcome   phaseOutcome
}

func (m *Manager) runExecutorJobStep(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, action ExecutorAction, abortMessage string) (executorJobStep, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return executorJobStep{}, fmt.Errorf("blue/green status is nil")
	}

	autoRollback, maxFailures := permittedRollback(cluster)
	run := executorRunID(autoRollback, bg)
	if action == ActionWaitGreenSynced && bg.Commitment != nil {
		if bg.Commitment.SyncBinding == "" {
			return executorJobStep{}, fmt.Errorf("missing Green synchronization candidate")
		}
		run = syncRunID(bg.Commitment.SyncBinding, run)
	}
	result, err := m.ensureExecutorJob(ctx, logger, cluster, action, operationScopedRunID(bg.OperationID, run))
	if errors.Is(err, errRetryDisabled) {
		return executorJobStep{Outcome: hold()}, nil
	}
	if errors.Is(err, errJobLimit) {
		return executorJobStep{Outcome: rollback(abortMessage)}, nil
	}
	if err != nil {
		return executorJobStep{}, err
	}

	decision, err := executorJobDecision(autoRollback, bg.JobFailureCount, maxFailures, result, abortMessage)
	if err != nil {
		return executorJobStep{}, err
	}

	if decision.Completed {
		// Keep the successful retry addressable while validation, a decision
		// or retirement still keeps us in this phase. Advancing clears it.
		if bg.Commitment == nil {
			bg.JobFailureCount = 0
			bg.LastJobFailure = ""
		}
		return executorJobStep{Completed: true, JobUID: result.UID}, nil
	}

	if decision.JobFailed {
		bg.LastJobFailure = decision.LastJobFailure

		shouldRetryOrRollback := autoRollback.Enabled && autoRollback.OnJobFailure
		if shouldRetryOrRollback {
			logger.Info("Job failure recorded",
				"job", decision.LastJobFailure,
				"failureCount", decision.NextFailureCount,
				"maxFailures", maxFailures,
				"action", action)
		} else {
			logger.Info("Upgrade executor Job failed; auto rollback/retry disabled, pausing",
				"job", decision.LastJobFailure,
				"action", action,
				"autoRollbackEnabled", autoRollback.Enabled,
				"onJobFailure", autoRollback.OnJobFailure)
		}
		bg.JobFailureCount = decision.NextFailureCount
	}

	if result.Running {
		logger.Info("Upgrade executor Job is in progress", "job", result.Name, "action", action)
	}

	return executorJobStep{Outcome: decision.Outcome}, nil
}

func syncRunID(binding, retry string) string {
	run := "sync-" + binding
	if retry != "" {
		run += "/" + retry
	}
	return run
}

// New operations opt into operation-scoped executor names. Unprefixed IDs belong
// to operations started by older operators and retain their existing Job names
// until completion, so replacing the operator does not replay an active phase.
const executorOperationIDPrefix = "bg-v2-"

func operationScopedRunID(operationID, runID string) string {
	if strings.HasPrefix(operationID, executorOperationIDPrefix) {
		return operationID + "/" + runID
	}
	return runID
}

var (
	errRetryDisabled = errors.New("automatic executor retry disabled")
	errJobLimit      = errors.New("executor failure limit reached")
)

// Observe a previous attempt even if its prerequisites have changed. The
// executor calls beforeCreate only when it needs to start a new Job.
func (m *Manager) ensureExecutorJob(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, action ExecutorAction, runID string) (*JobResult, error) {
	bg := cluster.Status.BlueGreen
	jobs := upgrade.ExecutorJobs{
		Client: m.client, Reader: m.reader, Scheme: m.scheme,
		ClientConfig: m.clientConfig, Verifier: m.operatorImageVerifier, Platform: m.Platform,
	}
	authorize := func(ctx context.Context) error {
		if action == ActionRemoveBluePeers {
			if err := m.checkServingRoute(ctx, cluster); err != nil {
				return err
			}
		}
		if bg.Commitment == nil {
			return nil
		}
		if err := m.checkExecutorAction(ctx, cluster, action); err != nil {
			return err
		}
		return m.checkLiveExecution(ctx, cluster)
	}
	beforeCreate := func(ctx context.Context) error {
		if err := authorize(ctx); err != nil {
			return err
		}
		if err := upgrade.EnsureUpgradeServiceAccount(ctx, m.client, cluster, constants.FieldOwnerOpenBaoOperator); err != nil {
			return err
		}
		// Both the reservation and the candidate can change during the write.
		return authorize(ctx)
	}
	return jobs.Ensure(ctx, logger, cluster, action, runID, bg.BlueRevision, bg.GreenRevision, beforeCreate)
}

func (m *Manager) checkExecutorAction(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, action ExecutorAction) error {
	if action == ActionRepairConsensus || action == ActionRemoveGreenPeers {
		return m.verifyBlue(ctx, cluster)
	}
	bg := cluster.Status.BlueGreen
	if bg.JobFailureCount > 0 {
		auto, limit := permittedRollback(cluster)
		if !auto.Enabled || !auto.OnJobFailure {
			return errRetryDisabled
		}
		if bg.JobFailureCount >= limit && upgrade.RecoveryForPhase(bg.Phase) != upgrade.CompleteTarget {
			return errJobLimit
		}
	}
	switch action {
	case ActionWaitGreenSynced:
		return m.checkSyncCandidate(ctx, cluster)
	case ActionPromoteGreenVoters:
		return m.verifyPromotion(ctx, cluster)
	case ActionJoinGreenNonVoters, ActionDemoteBlueNonVotersStepDown, ActionRemoveBluePeers:
		binding, err := m.observeCandidate(ctx, cluster)
		if err != nil {
			return err
		}
		if binding == "" {
			return fmt.Errorf("the Green workload is not ready for %s", action)
		}
	}
	return nil
}
