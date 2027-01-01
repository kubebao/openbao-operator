package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/security"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

const (
	backupJobNamePrefix = "backup-"
	backupJobTTLSeconds = portbackup.JobTTLSeconds
)

const (
	awsWebIdentityVolumeName     = "aws-iam-token"
	awsWebIdentityMountPath      = "/var/run/secrets/aws"
	awsWebIdentityTokenFile      = "/var/run/secrets/aws/token" // #nosec G101 -- This is a mount path constant, not a credential
	awsWebIdentityTokenAudience  = "sts.amazonaws.com"          // #nosec G101 -- This is a constant, not a credential
	openBaoTokenVolumeName       = "openbao-token"
	openBaoTokenMountPath        = "/var/run/secrets/tokens" // #nosec G101 -- This is a mount path constant, not a credential
	openBaoTokenFileRelativePath = "openbao-token"
	backupCredentialsVolumeName  = "backup-credentials"          // #nosec G101 -- This is a volume name constant, not a credential
	backupCredentialsMountPath   = "/etc/bao/backup/credentials" // #nosec G101 -- This is a mount path constant, not a credential
	backupTokenVolumeName        = "backup-token"
	backupTokenMountPath         = "/etc/bao/backup/token" // #nosec G101 -- This is a mount path constant, not a credential
	backupTLSCAVolumeName        = "tls-ca"
)

// Scheduled backups accept legacy counters and give success precedence.
// Pre-upgrade snapshots require a terminal condition after all Pods stop.
func scheduledBackupOutcome(job *batchv1.Job) batchv1.JobConditionType {
	switch {
	case kube.JobSucceeded(job):
		return batchv1.JobComplete
	case kube.JobFailed(job):
		return batchv1.JobFailed
	default:
		return ""
	}
}

func backupFailureDiagnostic(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) string {
	hint := ""
	if cluster.Spec.Backup != nil {
		hint = workloadidentity.FailureHint(cluster.Spec.Backup.Target, backupServiceAccountName(cluster))
	}
	return backupJobFailureMessage(job, hint)
}

func backupJobFailureMessage(job *batchv1.Job, failureHint string) string {
	message := ""
	if job == nil {
		message = "Backup Job failed."
	} else {
		for _, cond := range job.Status.Conditions {
			if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue && cond.Message != "" {
				message = fmt.Sprintf(
					"Backup Job %s failed: %s. Check kubectl logs job/%s -n %s.",
					job.Name,
					cond.Message,
					job.Name,
					job.Namespace,
				)
				break
			}
		}
	}

	if message == "" && job != nil {
		message = fmt.Sprintf(
			"Backup Job %s failed. Check kubectl logs job/%s -n %s.",
			job.Name,
			job.Name,
			job.Namespace,
		)
	}

	if strings.TrimSpace(failureHint) == "" {
		return message
	}

	return message + " " + strings.TrimSpace(failureHint)
}

// A verifier error can contain non-UTF-8 bytes. Store the same text that
// the API returns so encoding alone cannot invalidate a backup decision.
func backupFailureText(message string) string {
	return strings.ToValidUTF8(strings.TrimSpace(message), "\uFFFD")
}

// isRecordedFailure identifies the failed Job that status counted last.
// Releases before LastFailedJobUID left only its diagnostic.
func isRecordedFailure(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	status := cluster.Status.Backup
	if status.LastFailedJobUID != "" {
		return status.LastFailedJobUID == job.UID
	}
	return status.LastFailureReason == ReasonBackupFailed && scheduledBackupOutcome(job) == batchv1.JobFailed &&
		status.LastFailureMessage == backupFailureText(backupFailureDiagnostic(cluster, job))
}

// failureRecorded reports whether status already counts this failed Job or a
// later one. Acknowledging an old request, or deleting the latest Job, can
// select an older failure again.
func (jobs backupJobObservation) failureRecorded(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	if isRecordedFailure(cluster, job) {
		return true
	}
	status := cluster.Status.Backup
	if status.LastFailedJobCreationTime != nil && status.LastFailedJobName != "" {
		return newerThanJob(status.LastFailedJobCreationTime, status.LastFailedJobName, job)
	}

	// Older status lacks the ordering fields. Use the counted Job while
	// it is still listed, then fall back to the recorded attempt receipt.
	for i := range jobs.listed {
		if isRecordedFailure(cluster, &jobs.listed[i]) {
			return newerTerminalJob(&jobs.listed[i], job)
		}
	}

	if status.LastFailedJobUID == "" || status.LastAttemptTime == nil ||
		status.LastFailureTime == nil || status.LastFailureTime.Before(status.LastAttemptTime) {
		return false
	}
	receipt, err := decodeBackupAttempt(cluster, job)
	return err == nil && receipt != nil && receipt.Time.Truncate(time.Second).Before(status.LastAttemptTime.Time)
}

func setBackupFailure(status *openbaov1alpha1.BackupStatus, reason, message string) {
	if status == nil {
		return
	}
	status.LastFailureReason = strings.TrimSpace(reason)
	status.LastFailureMessage = backupFailureText(message)
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	status.LastFailureTime = &now
}

func clearBackupFailure(status *openbaov1alpha1.BackupStatus) {
	if status == nil {
		return
	}
	status.LastFailureReason = ""
	status.LastFailureMessage = ""
	status.LastFailureTime = nil
	status.LastFailedJobUID = ""
	status.LastFailedJobCreationTime = nil
	status.LastFailedJobName = ""
}

// ensureBackupJob submits the Job unless one with this name already exists.
func (m *Manager) ensureBackupJob(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string, attempt backupAttemptReceipt,
) error {
	key := types.NamespacedName{Namespace: cluster.Namespace, Name: jobName}
	job, err := opslifecycle.ReadManagedJob(ctx, m.reader, key, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "observe backup")
	if apierrors.IsNotFound(err) {
		return m.submitBackupJob(ctx, logger, cluster, key, attempt)
	}
	if err != nil {
		return fmt.Errorf("failed to get backup Job %s: %w", key, err)
	}
	switch scheduledBackupOutcome(job) {
	case batchv1.JobComplete:
		logger.Info("Backup Job completed successfully", "job", jobName)
	case batchv1.JobFailed:
		logger.Info("Backup Job failed", "job", jobName, "failed", job.Status.Failed)
	default:
		logger.V(1).Info("Backup Job is in progress", "job", jobName,
			"active", job.Status.Active, "succeeded", job.Status.Succeeded, "failed", job.Status.Failed)
	}
	return nil
}

func (m *Manager) submitBackupJob(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	key types.NamespacedName, attempt backupAttemptReceipt,
) error {
	logger.Info("Creating backup Job", "job", key.Name)
	// Retention ages snapshots by key timestamp. A delayed schedule must
	// use the creation attempt time so a fresh snapshot does not look old.
	backupKey, err := GenerateBackupKey(cluster.Spec.Backup.Target.PathPrefix,
		cluster.Namespace, cluster.Name, "", attempt.Time)
	if err != nil {
		return fmt.Errorf("failed to generate backup key: %w", err)
	}
	digest, err := m.verifyBackupExecutor(ctx, logger, cluster)
	if err != nil {
		return err
	}
	target := portworkload.StableVoterStatefulSetName(cluster)
	job, err := m.buildPreparedJob(ctx, cluster, JobOptions{
		JobName: key.Name, JobType: JobTypeScheduled, BackupKey: backupKey,
		VerifiedExecutorDigest: digest,
		TargetStatefulSetName:  target,
	})
	if err != nil {
		return fmt.Errorf("failed to build backup Job %s: %w", key, err)
	}
	receipt, err := json.Marshal(attempt)
	if err != nil {
		return fmt.Errorf("encode backup attempt receipt: %w", err)
	}
	job.Annotations[backupAttemptAnnotation] = string(receipt)
	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, m.scheme); err != nil {
		return fmt.Errorf("failed to prepare backup Job ownership %s: %w", key, err)
	}

	if err := m.markBackupSubmission(ctx, cluster, key.Name, target, attempt.ManualTrigger); err != nil {
		return fmt.Errorf("mark backup Job submission: %w", err)
	}
	if err := m.client.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create backup Job %s: %w", key, backupCreateError(err))
		}
		if _, readErr := opslifecycle.ReadManagedJob(ctx, m.reader, key, cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "use existing backup"); readErr != nil {
			return fmt.Errorf("backup Job create collided with an untrusted existing Job: %w", readErr)
		}
		logger.V(1).Info("Backup Job already exists after create attempt; ownership verified", "job", key.Name)
		return nil
	}

	logger.Info("Backup Job created", "job", key.Name, "backupKey", backupKey)
	logging.LogAuditEvent(logger, logging.EventBackupJobCreated, backupJobAuditFields(cluster, key.Name))
	if message, ok := workloadidentity.IdentityConfigurationEventMessage(
		cluster.Spec.Backup.Target, backupServiceAccountName(cluster)); ok {
		m.emitNormalEvent(cluster, ReasonBackupIdentityConfiguration, "%s", message)
	}
	m.emitNormalEvent(cluster, ReasonBackupJobCreated, "Created backup Job %s", key.Name)
	return nil
}

func (m *Manager) verifyBackupExecutor(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, error) {
	image, err := portbackup.ExecutorImage(cluster)
	if err != nil {
		return "", fmt.Errorf("failed to get backup executor image: %w", err)
	}
	if image == "" || !security.IsOperatorImageVerificationEnabled(cluster) {
		return "", nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, constants.ImageVerificationTimeout)
	defer cancel()
	digest, err := security.VerifyOperatorImageForCluster(verifyCtx, m.operatorImageVerifier, cluster, image)
	if err == nil {
		logger.Info("Backup executor image verified successfully", "digest", digest)
		return digest, nil
	}

	policy := security.FailurePolicy(cluster.Spec.OperatorImageVerification)
	if next := cluster.Status.Backup.DeepCopy(); next != nil {
		message := fmt.Sprintf("Backup executor image verification failed: %v", err)
		setBackupFailure(next, constants.ReasonBackupExecutorImageVerificationFailed, message)
		if _, patchErr := m.patchBackupProgress(ctx, cluster, next); patchErr != nil {
			if errors.Is(patchErr, errBackupObservationStale) {
				return "", patchErr
			}
			logger.Error(patchErr, "Failed to patch cluster status for image verification failure")
		}
	}
	if policy == constants.ImageVerificationFailurePolicyBlock {
		return "", fmt.Errorf("backup executor image verification failed (policy=Block): %w", err)
	}
	logger.Error(err, "Backup executor image verification failed but proceeding due to Warn policy", "image", image)
	return "", nil
}

func backupJobAuditFields(cluster *openbaov1alpha1.OpenBaoCluster, jobName string) map[string]string {
	return map[string]string{"cluster_namespace": cluster.Namespace, "cluster_name": cluster.Name, "job": jobName}
}

type backupJobProcessResult struct {
	completed            bool
	successfulCompletion bool
	statusUpdated        bool
}

func backupResultKey(job *batchv1.Job) string {
	return strings.TrimSpace(job.Annotations["openbao.org/backup-key"])
}

func (m *Manager) processBackupJob(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	job *batchv1.Job, jobs backupJobObservation,
) (backupJobProcessResult, error) {
	if job == nil {
		return backupJobProcessResult{}, nil
	}
	if err := opslifecycle.RequireManagedJobOwner("process backup", job, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return backupJobProcessResult{}, err
	}

	status := cluster.Status.Backup
	outcome := scheduledBackupOutcome(job)
	var backupKey, failureMessage string
	switch outcome {
	case batchv1.JobComplete:
		backupKey = backupResultKey(job)
		if backupKey == "" {
			return backupJobProcessResult{}, fmt.Errorf(
				"refusing to process successful backup Job %s/%s without openbao.org/backup-key", job.Namespace, job.Name)
		}
		// A recorded success can still need retention after a restart.
		if status.LastBackupName == backupKey {
			logger.V(1).Info("Backup Job success already processed", "job", job.Name, "backupKey", backupKey)
			return backupJobProcessResult{completed: true, successfulCompletion: true}, nil
		}
	case batchv1.JobFailed:
		if jobs.failureRecorded(cluster, job) {
			logger.V(1).Info("Backup Job failure already processed or superseded", "job", job.Name)
			return backupJobProcessResult{completed: true}, nil
		}
		failureMessage = backupFailureDiagnostic(cluster, job)
	default:
		return backupJobProcessResult{}, nil
	}
	if status.LastBackupTime != nil && job.CreationTimestamp.Before(status.LastBackupTime) {
		logger.V(1).Info("Skipping backup Job older than the last successful backup", "job", job.Name)
		return backupJobProcessResult{completed: true}, nil
	}

	next := status.DeepCopy()
	succeeded := outcome == batchv1.JobComplete
	if succeeded {
		summary, err := m.snapshotSummary(ctx, job)
		if err != nil {
			return backupJobProcessResult{}, err
		}
		next.LatestSnapshot = summary
		next.LastBackupSize = 0
		if summary != nil {
			next.LastBackupSize = summary.Size
		}
		next.SuccessfulBackups++
		now := metav1.NewTime(time.Now().Truncate(time.Second))
		next.LastBackupTime = &now
		next.LastBackupName = backupKey
		next.LastBackupDuration = ""
		if duration, ok := jobDuration(job); ok {
			next.LastBackupDuration = duration.String()
		}
		next.ConsecutiveFailures = 0
		clearBackupFailure(next)
	} else {
		next.ConsecutiveFailures++
		setBackupFailure(next, ReasonBackupFailed, failureMessage)
		next.LastFailedJobUID = job.UID
		next.LastFailedJobName = job.Name
		next.LastFailedJobCreationTime = nil
		if !job.CreationTimestamp.IsZero() {
			next.LastFailedJobCreationTime = job.CreationTimestamp.DeepCopy()
		}
	}
	return m.commitBackupJobResult(ctx, logger, cluster, job.Name, next, succeeded)
}

func (m *Manager) commitBackupJobResult(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string, next *openbaov1alpha1.BackupStatus, succeeded bool,
) (backupJobProcessResult, error) {
	confirmed, err := m.patchBackupProgress(ctx, cluster, next)
	if !confirmed {
		if succeeded {
			return backupJobProcessResult{}, fmt.Errorf("failed to patch backup status (success): %w", err)
		}
		return backupJobProcessResult{}, fmt.Errorf("failed to patch backup status (failed): %w", err)
	}

	// Read-back can already see a later update. Report this committed result
	// exactly once, then return any stale observation error to the caller.
	fields := backupJobAuditFields(cluster, jobName)
	if succeeded {
		logger.Info("Backup Job completed successfully, status updated", "job", jobName,
			"lastBackupTime", *next.LastBackupTime, "backupKey", next.LastBackupName)
		logging.LogAuditEvent(logger, logging.EventBackupJobSucceeded, fields)
		m.emitNormalEvent(cluster, ReasonBackupCompleted, "Backup completed successfully from Job %s", jobName)
	} else {
		logger.Error(fmt.Errorf("backup job failed"), "Backup Job failed, status updated",
			"job", jobName, "consecutiveFailures", next.ConsecutiveFailures)
		fields["consecutive_failures"] = fmt.Sprintf("%d", next.ConsecutiveFailures)
		logging.LogAuditEvent(logger, logging.EventBackupJobFailed, fields)
		m.emitWarningEvent(cluster, ReasonBackupFailed, "Backup Job %s failed", jobName)
	}
	return backupJobProcessResult{completed: true, successfulCompletion: succeeded, statusUpdated: true}, err
}

func backupJobName(cluster *openbaov1alpha1.OpenBaoCluster, scheduledTime time.Time) string {
	return backupJobNamePrefix + cluster.Name + "-" + scheduledTime.UTC().Format("20060102-150405")
}
