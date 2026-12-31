package restore

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

type restoreDecisionKind uint8

const (
	restoreDecisionIdle restoreDecisionKind = iota
	restoreDecisionMarkUnknown
	restoreDecisionCreateJob
	restoreDecisionAdoptLegacyJob
	restoreDecisionRecordCreatedReceipt
	restoreDecisionRecordSucceededJob
	restoreDecisionRecordFailedJob
	restoreDecisionPollJob
	restoreDecisionFinishTerminal
	restoreDecisionFailRestore
	restoreDecisionCompleteRestore
)

// restoreState projects observed facts into the next operation. The execution
// receipt on OpenBaoRestore remains the durable lifecycle state.
type restoreState struct {
	executionStage openbaov1alpha1.RestoreExecutionStage
	terminalResult openbaov1alpha1.RestoreExecutionResult
	legacy         bool
	jobTerminal    batchv1.JobConditionType
	unknownMessage string
	waitMessage    string
	failureMessage string
}

type restoreDecision struct {
	kind    restoreDecisionKind
	message string
}

func decideRestore(state restoreState) restoreDecision {
	if state.failureMessage != "" {
		return restoreDecision{kind: restoreDecisionFailRestore, message: state.failureMessage}
	}
	if state.unknownMessage != "" {
		return restoreDecision{kind: restoreDecisionMarkUnknown, message: state.unknownMessage}
	}
	if state.legacy {
		return restoreDecision{kind: restoreDecisionAdoptLegacyJob}
	}

	switch state.executionStage {
	case openbaov1alpha1.RestoreExecutionStagePrepared:
		return restoreDecision{kind: restoreDecisionCreateJob}
	case openbaov1alpha1.RestoreExecutionStageCommitted:
		// Persist creation before acting on a terminal Job, even if it has finished.
		return restoreDecision{kind: restoreDecisionRecordCreatedReceipt}
	case openbaov1alpha1.RestoreExecutionStageCreated:
		switch state.jobTerminal {
		case batchv1.JobComplete:
			return restoreDecision{kind: restoreDecisionRecordSucceededJob}
		case batchv1.JobFailed:
			return restoreDecision{kind: restoreDecisionRecordFailedJob}
		default:
			return restoreDecision{kind: restoreDecisionPollJob}
		}
	case openbaov1alpha1.RestoreExecutionStageTerminalObserved:
		switch state.terminalResult {
		case openbaov1alpha1.RestoreExecutionResultSucceeded, openbaov1alpha1.RestoreExecutionResultFailed:
			return restoreDecision{kind: restoreDecisionFinishTerminal}
		default:
			return restoreDecision{
				kind: restoreDecisionMarkUnknown,
				message: fmt.Sprintf(
					"Restore terminal receipt has unsupported result %q. The operator will not create or recreate a restore Job.",
					state.terminalResult,
				),
			}
		}
	case openbaov1alpha1.RestoreExecutionStageFollowThroughComplete:
		// Older controllers recorded this after post-restore follower restarts.
		// Honor the receipt without repeating snapshot submission or recovery.
		return restoreDecision{kind: restoreDecisionCompleteRestore}
	case openbaov1alpha1.RestoreExecutionStageUnknown:
		return restoreDecision{kind: restoreDecisionIdle}
	default:
		return restoreDecision{
			kind: restoreDecisionMarkUnknown,
			message: fmt.Sprintf(
				"Restore execution has unsupported stage %q. The operator will not create or recreate a restore Job.",
				state.executionStage,
			),
		}
	}
}

type restoreObservation struct {
	state   restoreState
	cluster *openbaov1alpha1.OpenBaoCluster
	job     *batchv1.Job
}

func (m *Manager) observeRestore(
	ctx context.Context,
	restore *openbaov1alpha1.OpenBaoRestore,
) (restoreObservation, error) {
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, types.NamespacedName{
		Namespace: restore.Namespace,
		Name:      restore.Spec.Cluster,
	}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			if restore.Status.Execution != nil && !ExecutionCommitted(restore.Status.Execution) {
				return restoreObservation{state: restoreState{failureMessage: "Original target disappeared before execution commitment"}}, nil
			}
			return unknownRestoreObservation(nil, "Original target is absent; acknowledge Abandon after administrator inspection."), nil
		}
		return restoreObservation{}, fmt.Errorf("failed to get target cluster: %w", err)
	}

	if restore.Status.Execution != nil && restore.Status.Execution.TargetUID != "" &&
		restore.Status.Execution.TargetUID != cluster.UID {
		if !ExecutionCommitted(restore.Status.Execution) {
			return restoreObservation{cluster: cluster, state: restoreState{failureMessage: "Original target cluster was replaced before execution commitment"}}, nil
		}
		return unknownRestoreObservation(cluster, "Original target cluster was replaced; administrator investigation is required."), nil
	}
	if restore.Status.Execution == nil {
		return m.observeLegacyRestoreJob(ctx, restore, cluster)
	}
	if err := validateRestoreExecutionIdentity(restore); err != nil {
		return unknownRestoreObservation(
			cluster,
			fmt.Sprintf("Restore execution identity is inconsistent: %v. The operator will not create or recreate a restore Job. Follow the administrator recovery runbook and acknowledge Resume or Abandon.", err),
		), nil
	}

	observation := restoreObservation{
		cluster: cluster,
		state: restoreState{
			executionStage: restore.Status.Execution.Stage,
			terminalResult: restore.Status.Execution.TerminalResult,
		},
	}

	switch observation.state.executionStage {
	case openbaov1alpha1.RestoreExecutionStageCommitted, openbaov1alpha1.RestoreExecutionStageCreated:
		return m.observeRestoreJob(ctx, restore, observation)
	default:
		return observation, nil
	}
}

func (m *Manager) observeLegacyRestoreJob(
	ctx context.Context,
	restore *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (restoreObservation, error) {
	job, err := opslifecycle.ReadManagedJob(ctx, m.reader, types.NamespacedName{
		Namespace: restore.Namespace,
		Name:      restoreJobName(restore),
	}, restore, openbaov1alpha1.GroupVersion.WithKind("OpenBaoRestore"), "observe restore")
	if apierrors.IsNotFound(err) {
		return unknownRestoreObservation(
			cluster,
			"Restore is Running without an execution receipt and its Job is missing. The Job may have completed before the controller recorded it, so the operator will not recreate it. Follow the administrator recovery runbook and acknowledge Resume or Abandon.",
		), nil
	}
	if err != nil {
		return restoreObservation{}, fmt.Errorf("failed to get restore job: %w", err)
	}

	operationID := restoreExecutionOperationID(restore)
	if jobOperationID := job.Annotations[restoreExecutionIDAnnotation]; jobOperationID != "" && jobOperationID != operationID {
		return unknownRestoreObservation(
			cluster,
			fmt.Sprintf("Existing restore Job %s has operation ID %q, expected %q. The operator will not adopt or recreate it.", job.Name, jobOperationID, operationID),
		), nil
	}

	return restoreObservation{
		cluster: cluster,
		job:     job,
		state:   restoreState{legacy: true},
	}, nil
}

func (m *Manager) observeRestoreJob(
	ctx context.Context,
	restore *openbaov1alpha1.OpenBaoRestore,
	observation restoreObservation,
) (restoreObservation, error) {
	committed := observation.state.executionStage == openbaov1alpha1.RestoreExecutionStageCommitted
	operation := "observe restore"
	jobDescription := "restore Job"
	if committed {
		operation = "observe committed restore"
		jobDescription = "committed restore Job"
	}
	job, err := opslifecycle.ReadManagedJob(ctx, m.reader, types.NamespacedName{
		Namespace: restore.Namespace,
		Name:      restore.Status.Execution.JobName,
	}, restore, openbaov1alpha1.GroupVersion.WithKind("OpenBaoRestore"), operation)
	if apierrors.IsNotFound(err) {
		if committed {
			observation.state.unknownMessage = fmt.Sprintf("Committed restore Job %s is missing before a creation receipt was persisted. Its execution result is unknown, so the operator will not recreate it. Follow the administrator recovery runbook and acknowledge Resume or Abandon.", restore.Status.Execution.JobName)
		} else {
			observation.state.unknownMessage = fmt.Sprintf("Restore Job %s is missing after its creation receipt was persisted. Its execution result is unknown, so the operator will not recreate it. Follow the administrator recovery runbook and acknowledge Resume or Abandon.", restore.Status.Execution.JobName)
		}
		return observation, nil
	}
	if err != nil {
		return restoreObservation{}, fmt.Errorf("failed to get %s: %w", jobDescription, err)
	}
	if err := validateRestoreExecutionJob(restore.Status.Execution, job); err != nil {
		if committed {
			observation.state.unknownMessage = fmt.Sprintf("Committed restore Job identity is inconsistent: %v. The operator will not recreate it.", err)
		} else {
			observation.state.unknownMessage = fmt.Sprintf("Restore Job identity no longer matches its creation receipt: %v. The operator will not recreate it.", err)
		}
		return observation, nil
	}

	claimIssue, err := m.validateClaimExecutor(ctx, restore)
	if err != nil {
		return restoreObservation{}, err
	}
	if claimIssue != "" {
		observation.state.unknownMessage = "Submission claim requires administrator investigation: " + claimIssue
		return observation, nil
	}

	observation.job = job
	// A terminal Job condition alone cannot establish that the restore
	// executor stopped. Its owned Pods can outlive that status update.
	observation.state.jobTerminal = kube.JobTerminalCondition(job)
	if observation.state.jobTerminal != "" {
		pending, err := m.restoreExecutorPending(ctx, job)
		if err != nil {
			return restoreObservation{}, err
		}
		if pending != "" {
			observation.state.jobTerminal = ""
			observation.state.waitMessage = pending
		}
	}
	return observation, nil
}

func unknownRestoreObservation(
	cluster *openbaov1alpha1.OpenBaoCluster,
	message string,
) restoreObservation {
	return restoreObservation{
		cluster: cluster,
		state:   restoreState{unknownMessage: message},
	}
}
