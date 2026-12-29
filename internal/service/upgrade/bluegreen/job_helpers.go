package bluegreen

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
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
	Outcome   phaseOutcome
}

func (m *Manager) runExecutorJobStep(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, action ExecutorAction, abortMessage string) (executorJobStep, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return executorJobStep{}, fmt.Errorf("blue/green status is nil")
	}

	autoRollback, maxFailures := rollbackSettings(cluster.Spec.Upgrade)
	runID := operationScopedRunID(bg.OperationID,
		executorRunID(autoRollback, bg.JobFailureCount))

	result, err := upgrade.EnsureExecutorJob(
		ctx,
		m.client,
		m.reader,
		m.scheme,
		logger,
		cluster,
		action,
		runID,
		bg.BlueRevision,
		bg.GreenRevision,
		m.clientConfig,
		m.operatorImageVerifier,
		m.Platform,
	)
	if err != nil {
		return executorJobStep{}, err
	}

	decision, err := executorJobDecision(autoRollback, bg.JobFailureCount, maxFailures, result, abortMessage)
	if err != nil {
		return executorJobStep{}, err
	}

	if decision.Completed {
		bg.JobFailureCount = 0
		bg.LastJobFailure = ""
		return executorJobStep{Completed: true}, nil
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
