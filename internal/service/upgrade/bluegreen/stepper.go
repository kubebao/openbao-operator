package bluegreen

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

type podSnapshot struct {
	Ready    bool
	Unsealed bool
	Active   bool
	Deleting bool
}

func countReadyUnsealedPods(pods []podSnapshot) int {
	ready := 0
	for i := range pods {
		pod := &pods[i]
		if pod.Deleting {
			continue
		}
		if pod.Ready && pod.Unsealed {
			ready++
		}
	}
	return ready
}

func leaderObserved(pods []podSnapshot) bool {
	for i := range pods {
		pod := &pods[i]
		if pod.Deleting {
			continue
		}
		if pod.Active {
			return true
		}
	}
	return false
}

func demotionPreconditionsSatisfied(
	greenPods []podSnapshot,
	desiredGreenPods int,
) (ok bool, message string) {
	if desiredGreenPods < 1 {
		desiredGreenPods = 1
	}

	readyUnsealed := countReadyUnsealedPods(greenPods)
	if readyUnsealed < desiredGreenPods {
		return false, fmt.Sprintf("blocking demotion: ready+unsealed Green pods %d < desired %d", readyUnsealed, desiredGreenPods)
	}

	return true, ""
}

func cleanupPreconditionsSatisfied(greenPods []podSnapshot, desiredGreenPods int, leaderOK bool) (ok bool, message string) {
	if desiredGreenPods < 1 {
		desiredGreenPods = 1
	}

	readyUnsealed := countReadyUnsealedPods(greenPods)
	if readyUnsealed < desiredGreenPods {
		return false, fmt.Sprintf("blocking cleanup: ready+unsealed Green pods %d < desired %d", readyUnsealed, desiredGreenPods)
	}

	if !leaderOK {
		return false, "blocking cleanup: green leader not yet observed"
	}

	return true, ""
}

// A policy edit must not change the identity of an outstanding retry.
// Only legacy attempts used the live retry setting to select their Job.
func executorRunID(autoRollback openbaov1alpha1.AutoRollbackConfig, bg *openbaov1alpha1.BlueGreenStatus) string {
	if bg.JobFailureCount <= 0 || bg.Commitment == nil && (!autoRollback.Enabled || !autoRollback.OnJobFailure) {
		return ""
	}
	return fmt.Sprintf("retry-%d", bg.JobFailureCount)
}

type executorDecision struct {
	Completed        bool
	Outcome          phaseOutcome
	NextFailureCount int32
	JobFailed        bool
	LastJobFailure   string
}

func executorJobDecision(
	autoRollback openbaov1alpha1.AutoRollbackConfig,
	currentFailureCount int32,
	maxFailures int32,
	result *JobResult,
	abortMessage string,
) (executorDecision, error) {
	if result == nil {
		return executorDecision{}, fmt.Errorf("job result is required")
	}
	if maxFailures <= 0 {
		maxFailures = defaultMaxJobFailures
	}

	if result.Succeeded {
		return executorDecision{Completed: true}, nil
	}
	if result.Running {
		return executorDecision{Outcome: requeueAfterOutcome(constants.RequeueShort), NextFailureCount: currentFailureCount}, nil
	}
	if !result.Failed {
		return executorDecision{}, fmt.Errorf("invalid job result: neither running, failed, nor succeeded")
	}

	decision := executorDecision{JobFailed: true, LastJobFailure: result.Name}
	if !autoRollback.Enabled || !autoRollback.OnJobFailure {
		decision.NextFailureCount = max(1, currentFailureCount)
		decision.Outcome = hold()
		return decision, nil
	}
	decision.NextFailureCount = currentFailureCount + 1
	if decision.NextFailureCount >= maxFailures {
		decision.Outcome = rollback(abortMessage)
	} else {
		decision.Outcome = requeueAfterOutcome(constants.RequeueShort)
	}
	return decision, nil
}

type hookDecision struct {
	Handled bool
	Outcome phaseOutcome
}

func validationHookDecision(rollbackOnFailure bool, hookJob *JobResult, failureReason string) (hookDecision, error) {
	if hookJob == nil {
		return hookDecision{Handled: false}, nil
	}

	if hookJob.Running {
		return hookDecision{Handled: true, Outcome: requeueAfterOutcome(constants.RequeueShort)}, nil
	}
	if hookJob.Failed {
		if rollbackOnFailure {
			return hookDecision{Handled: true, Outcome: rollback(failureReason)}, nil
		}
		return hookDecision{Handled: true, Outcome: hold()}, nil
	}
	if hookJob.Succeeded {
		return hookDecision{Handled: false}, nil
	}

	return hookDecision{}, fmt.Errorf("invalid hook job result: neither running, failed, nor succeeded")
}

func prePromotionHookDecision(autoRollback openbaov1alpha1.AutoRollbackConfig, hookJob *JobResult, failureReason string) (hookDecision, error) {
	return validationHookDecision(autoRollback.Enabled && autoRollback.OnValidationFailure, hookJob, failureReason)
}
