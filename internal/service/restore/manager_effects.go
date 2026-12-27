package restore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

const restorePreparationExpiredMessage = "The restore preparation deadline expired before Job creation. " +
	"Check the restore prerequisites and create a new OpenBaoRestore to retry."

// handleRunning manages the restore Job and checks for completion.
func (m *Manager) handleRunning(ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore) (ctrl.Result, error) {
	observation, err := m.observeRestore(ctx, restore)
	if err != nil {
		return ctrl.Result{}, err
	}
	return m.applyRestoreDecision(ctx, logger, restore, observation, decideRestore(observation.state))
}

func (m *Manager) applyRestoreDecision(
	ctx context.Context,
	logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
	observation restoreObservation,
	decision restoreDecision,
) (ctrl.Result, error) {
	switch decision.kind {
	case restoreDecisionIdle:
		return ctrl.Result{}, nil
	case restoreDecisionMarkUnknown:
		return ctrl.Result{}, m.markRestoreExecutionUnknown(ctx, restore, decision.message)
	case restoreDecisionCreateJob:
		if !time.Now().Before(restorePreparationDeadline(restore.Status.Execution)) {
			return m.failRestore(ctx, logger, restore, restorePreparationExpiredMessage)
		}
		if done, err := m.renewRunningRestoreLock(ctx, logger, restore, observation.cluster); done || err != nil {
			return ctrl.Result{}, err
		}
		return m.createRestoreJob(ctx, logger, restore, observation.cluster, restore.Status.Execution.JobName)
	case restoreDecisionAdoptLegacyJob:
		return m.adoptLegacyRestoreJob(ctx, logger, restore, observation)
	case restoreDecisionRecordCreatedReceipt:
		if err := m.markRestoreExecutionCreated(ctx, restore, observation.job); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to persist restore Job creation receipt: %w", err)
		}
		return ctrl.Result{RequeueAfter: restoreRequeueImmediately}, nil
	case restoreDecisionRecordSucceededJob:
		if err := m.markRestoreExecutionTerminal(ctx, restore, openbaov1alpha1.RestoreExecutionResultSucceeded); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to persist successful restore Job receipt: %w", err)
		}
		return m.finishTerminalExecution(ctx, logger, restore, nil)
	case restoreDecisionRecordFailedJob:
		if done, err := m.renewRunningRestoreLock(ctx, logger, restore, observation.cluster); done || err != nil {
			return ctrl.Result{}, err
		}
		if err := m.markRestoreExecutionTerminal(ctx, restore, openbaov1alpha1.RestoreExecutionResultFailed); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to persist failed restore Job receipt: %w", err)
		}
		return m.finishTerminalExecution(ctx, logger, restore, observation.job)
	case restoreDecisionPollJob:
		if done, err := m.renewRunningRestoreLock(ctx, logger, restore, observation.cluster); done || err != nil {
			return ctrl.Result{}, err
		}
		original := restore.DeepCopy()
		restore.Status.Message = restoreJobRunningStatusMessage(observation.job.Name)
		if observation.state.waitMessage != "" {
			restore.Status.Message = observation.state.waitMessage
		}
		if err := m.patchStatus(ctx, restore, original); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to patch restore status while job is running: %w", err)
		}
		return ctrl.Result{RequeueAfter: restoreRequeueJobPoll}, nil
	case restoreDecisionFinishTerminal:
		return m.finishTerminalExecution(ctx, logger, restore, nil)
	case restoreDecisionFailRestore:
		return m.failRestore(ctx, logger, restore, decision.message)
	case restoreDecisionCompleteRestore:
		return ctrl.Result{}, m.completeRestore(ctx, logger, restore, "Restore completed successfully after post-restore recovery")
	default:
		return ctrl.Result{}, fmt.Errorf("unsupported restore decision %d", decision.kind)
	}
}

func (m *Manager) adoptLegacyRestoreJob(
	ctx context.Context,
	logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
	observation restoreObservation,
) (ctrl.Result, error) {
	operationID := restoreExecutionOperationID(restore)
	original := restore.DeepCopy()
	now := metav1.Now()
	restore.Status.Execution = &openbaov1alpha1.RestoreExecutionStatus{
		OperationID: operationID,
		Stage:       openbaov1alpha1.RestoreExecutionStageCreated,
		JobName:     observation.job.Name,
		JobUID:      observation.job.UID,
		PreparedAt:  &now,
		CommittedAt: &now,
		CreatedAt:   &now,
	}
	restore.Status.Message = fmt.Sprintf("Adopted existing restore Job %s and persisted its execution receipt.", observation.job.Name)
	if err := m.patchStatus(ctx, restore, original); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to persist legacy restore Job receipt: %w", err)
	}
	logger.Info("Adopted existing restore Job without a prior execution receipt", "job", observation.job.Name, "operationID", operationID)

	nextObservation, err := m.observeRestoreJob(ctx, restore, restoreObservation{
		cluster: observation.cluster,
		state:   restoreState{executionStage: openbaov1alpha1.RestoreExecutionStageCreated},
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	return m.applyRestoreDecision(ctx, logger, restore, nextObservation, decideRestore(nextObservation.state))
}

func (m *Manager) renewRunningRestoreLock(
	ctx context.Context,
	logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (bool, error) {
	lock := restoreOperationLock(restore)
	lockHeldByUs := lock.IsHeldBy(cluster.Status.OperationLock)
	if _, err := m.acquireRestoreLock(ctx, restore, cluster, nil); err != nil {
		if opslifecycle.IsLockHeld(err) {
			logging.LogAuditEvent(logger, logging.EventRestoreLockLost, map[string]string{
				"cluster_namespace": restore.Namespace,
				"cluster_name":      restore.Spec.Cluster,
				"restore_name":      restore.Name,
			})
			m.emitWarningEvent(restore, ReasonOperationLockLost, "Restore lost the cluster operation lock while running")
			if restoreExecutionCommitted(restore.Status.Execution) {
				logger.Info("Restore lost the operation lock after execution commitment; continuing observation and post-restore recovery",
					"operationID", restore.Status.Execution.OperationID,
					"executionStage", restore.Status.Execution.Stage)
				return false, nil
			}
			_, failErr := m.failRestore(
				ctx,
				logger,
				restore,
				"Restore stopped because another operation took the cluster operation lock while the restore Job was running. Check concurrent backup or upgrade activity, then create a new OpenBaoRestore to retry.",
			)
			return true, failErr
		}
		return false, fmt.Errorf("failed to renew cluster operation lock: %w", err)
	}
	if !lockHeldByUs {
		logging.LogAuditEvent(logger, logging.EventOperationLockAcquired, map[string]string{
			"cluster_namespace": restore.Namespace,
			"cluster_name":      restore.Spec.Cluster,
			"restore_name":      restore.Name,
			"operation":         string(openbaov1alpha1.ClusterOperationRestore),
			"holder":            lock.Holder,
		})
	}

	return false, nil
}

func (m *Manager) rejectRestoreExecutorImage(
	ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster, cause error,
) (ctrl.Result, error) {
	// A new JWT role or inherited image can invalidate an earlier rejection.
	if restoreExecutorMode(restore, cluster) == constants.ExecutorModeRestoreReadOnlySource {
		// Deletion cannot be reversed. Preserve the image error and release the
		// reservation instead of retrying against a terminating target.
		_, err := m.readLockedTarget(ctx, restore, cluster)
		if err != nil && !errors.Is(err, errRestoreTargetDeleting) {
			return ctrl.Result{}, fmt.Errorf("recheck target before rejecting restore executor image: %w", err)
		}
	}
	return m.failRestore(ctx, logger, restore, fmt.Sprintf("failed to determine restore executor image: %v", cause))
}

// Build the Job from the final readiness check before placing a new hold.
func (m *Manager) prepareRestoreCommit(ctx context.Context, logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster, digest string,
) (*batchv1.Job, *ctrl.Result, error) {
	identity, result, err := m.validatePreparedRestore(ctx, logger, restore, cluster)
	if err != nil || result != nil {
		return nil, result, err
	}
	job, err := m.buildRestoreJob(restore, cluster, digest, identity)
	if err != nil {
		failed, err := m.failRestore(ctx, logger, restore, fmt.Sprintf("failed to build restore job: %v", err))
		return nil, &failed, err
	}
	if err := opslifecycle.PrepareManagedJobOwner(job, restore, m.scheme); err != nil {
		return nil, nil, fmt.Errorf("failed to prepare restore Job ownership: %w", err)
	}
	if err := m.holdTarget(ctx, restore, cluster); err != nil {
		return nil, nil, err
	}
	// The hold protects only the target. Recheck the independent source
	// after the hold round trip, just before committing the restore.
	result, err = m.validateRestoreSourceAndDeadline(ctx, logger, restore)
	return job, result, err
}

func (m *Manager) createRestoreJob(
	ctx context.Context,
	logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
) (ctrl.Result, error) {
	if restore.Status.Execution == nil || restore.Status.Execution.Stage != openbaov1alpha1.RestoreExecutionStagePrepared {
		return ctrl.Result{}, fmt.Errorf("restore execution must be Prepared before Job creation")
	}
	if err := validateRestoreExecutionIdentity(restore); err != nil {
		return ctrl.Result{}, fmt.Errorf("invalid prepared restore execution: %w", err)
	}

	executorImage, err := getRestoreExecutorImage(restore, cluster)
	if err != nil {
		return m.rejectRestoreExecutorImage(ctx, logger, restore, cluster, err)
	}

	verifiedExecutorDigest := ""
	if executorImage != "" && security.IsOperatorImageVerificationEnabled(cluster) {
		verifyCtx, cancel := context.WithTimeout(ctx, constants.ImageVerificationTimeout)
		defer cancel()

		digest, err := security.VerifyOperatorImageForCluster(verifyCtx, logger, m.operatorImageVerifier, cluster, executorImage)
		if err != nil {
			failurePolicy := ""
			if cluster.Spec.OperatorImageVerification != nil {
				failurePolicy = cluster.Spec.OperatorImageVerification.FailurePolicy
			}
			if failurePolicy == "" {
				failurePolicy = constants.ImageVerificationFailurePolicyBlock
			}
			if failurePolicy == constants.ImageVerificationFailurePolicyBlock {
				if operatorerrors.IsTransient(err) {
					original := restore.DeepCopy()
					restore.Status.Message = fmt.Sprintf("Waiting for restore executor image verification before creating the restore Job: %v", err)
					if statusErr := m.patchStatus(ctx, restore, original); statusErr != nil {
						return ctrl.Result{}, fmt.Errorf("failed to patch restore status after transient image verification failure: %w", statusErr)
					}
					return ctrl.Result{RequeueAfter: restoreRequeueJobPoll}, nil
				}
				return m.failRestore(
					ctx,
					logger,
					restore,
					fmt.Sprintf("Restore executor image verification failed: %v. Check image verification configuration or use failurePolicy=Warn if that is intended, then create a new OpenBaoRestore to retry.", err),
				)
			}
			logger.Error(err, "Restore executor image verification failed but proceeding due to Warn policy", "image", executorImage)
		} else {
			verifiedExecutorDigest = digest
			logger.Info("Restore executor image verified successfully", "digest", digest)
		}
	}

	job, result, err := m.prepareRestoreCommit(ctx, logger, restore, cluster, verifiedExecutorDigest)
	if err != nil {
		return ctrl.Result{}, err
	}
	if result != nil {
		return *result, nil
	}
	if err := m.markRestoreExecutionCommitted(ctx, restore); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to persist restore Job creation commitment: %w", err)
	}

	if err := m.client.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			existing, readErr := opslifecycle.ReadManagedJob(
				ctx,
				m.reader,
				types.NamespacedName{Namespace: restore.Namespace, Name: jobName},
				restore,
				openbaov1alpha1.GroupVersion.WithKind("OpenBaoRestore"),
				"use existing restore",
			)
			if readErr != nil {
				return ctrl.Result{}, fmt.Errorf("restore Job create collided with an untrusted existing Job: %w", readErr)
			}
			if receiptErr := m.markRestoreExecutionCreated(ctx, restore, existing); receiptErr != nil {
				return ctrl.Result{}, fmt.Errorf("failed to persist existing restore Job creation receipt: %w", receiptErr)
			}
			logger.V(1).Info("Restore job already exists after create attempt; ownership verified", "job", jobName)
			return ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
		}

		existing, readErr := opslifecycle.ReadManagedJob(
			ctx,
			m.reader,
			types.NamespacedName{Namespace: restore.Namespace, Name: jobName},
			restore,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoRestore"),
			"resolve ambiguous restore create",
		)
		if readErr == nil {
			if receiptErr := m.markRestoreExecutionCreated(ctx, restore, existing); receiptErr != nil {
				return ctrl.Result{}, fmt.Errorf("failed to persist restore Job receipt after ambiguous create: %w", receiptErr)
			}
			return ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
		}
		if !apierrors.IsNotFound(readErr) {
			return ctrl.Result{}, fmt.Errorf("failed to resolve restore Job create error %v: %w", err, readErr)
		}

		message := fmt.Sprintf("Restore Job creation returned an error after execution %s was committed: %v. The Job is not observable, so its execution state is unknown and the operator will not retry creation.", restore.Status.Execution.OperationID, err)
		if statusErr := m.markRestoreExecutionUnknown(ctx, restore, message); statusErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to record ambiguous restore Job creation after error %v: %w", err, statusErr)
		}
		return ctrl.Result{}, nil
	}
	if err := m.markRestoreExecutionCreated(ctx, restore, job); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to persist restore Job creation receipt: %w", err)
	}

	logger.Info("Created restore job", "job", jobName)
	logging.LogAuditEvent(logger, logging.EventRestoreJobCreated, map[string]string{
		"cluster_namespace": restore.Namespace,
		"cluster_name":      restore.Spec.Cluster,
		"restore_name":      restore.Name,
		"job":               jobName,
	})
	if message, ok := workloadidentity.IdentityConfigurationEventMessage(restore.Spec.Source.Target, resourceidentity.RestoreServiceAccountName(cluster, restore)); ok {
		m.emitNormalEvent(restore, ReasonRestoreIdentityConfiguration, "%s", message)
	}
	m.emitNormalEvent(restore, ReasonRestoreJobCreated, "Created restore Job %s", jobName)

	return ctrl.Result{RequeueAfter: restoreRequeueJobCheck}, nil
}

// A persisted terminal receipt closes the claim window. A legacy execution
// without a recorded target UID cannot rule out submission. The live Job
// supplies diagnostics only. Kubernetes can remove it before the next pass.
func (m *Manager) finishTerminalExecution(
	ctx context.Context, logger logr.Logger, request *openbaov1alpha1.OpenBaoRestore, job *batchv1.Job,
) (ctrl.Result, error) {
	execution := request.Status.Execution
	if execution.TerminalResult == openbaov1alpha1.RestoreExecutionResultFailed &&
		execution.TargetUID != "" && request.Status.SubmissionClaim == nil {
		return m.failRestore(ctx, logger, request, restoreJobFailedStatusMessage(job,
			"The operator confirmed that no snapshot was submitted."))
	}

	return ctrl.Result{}, m.markRestoreExecutionUnknown(ctx, request, restoreApplicationMessage(request, job))
}
