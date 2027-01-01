package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/security"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) createPreUpgradeBackupJob(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	p := cluster.Status.RollingPreparation()
	if p == nil || p.SnapshotJob == "" || p.SnapshotUID != "" || p.SnapshotComplete || p.SnapshotStopping || !core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		return rollingAttemptChanged()
	}
	jobName := p.SnapshotJob
	logger.Info("Creating pre-upgrade backup job", "job", jobName)

	if m.backupRuntime == nil {
		return operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed, fmt.Errorf("backup runtime is not configured"))
	}
	if err := m.backupRuntime.EnsureJobAccess(ctx, cluster); err != nil {
		return operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed, err)
	}
	verifiedExecutorDigest, err := m.verifySnapshotExecutor(ctx, logger, cluster)
	if err != nil {
		return operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed, err)
	}

	job, err := m.buildPreUpgradeBackupJob(ctx, cluster, jobName, verifiedExecutorDigest)
	if err != nil {
		return err
	}

	if _, err := m.readRollingStart(ctx, cluster); err != nil {
		return err
	}
	if err := m.client.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create backup job: %w", err)
		}
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: jobName}
		if _, readErr := opslifecycle.ReadManagedJob(ctx, m.jobReader(), key, cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "use existing pre-upgrade backup"); readErr != nil {
			return fmt.Errorf("pre-upgrade backup Job create collided with an untrusted existing Job: %w", readErr)
		}
		logger.V(1).Info("Pre-upgrade backup job already exists after create attempt; ownership verified", "job", jobName)
		return nil
	}

	if err := m.saveSnapshotObservation(ctx, cluster, job, false); err != nil {
		return err
	}
	logger.Info("Pre-upgrade backup job created", "job", jobName)
	logging.LogAuditEvent(logger, logging.EventPreUpgradeSnapshotJobCreated, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"job":               jobName,
	})
	m.emitNormalEvent(cluster, upgrade.ReasonPreUpgradeSnapshotJobCreated, "Created pre-upgrade snapshot Job %s", jobName)
	return nil
}

func (m *Manager) verifySnapshotExecutor(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, error) {
	image, err := portbackup.ExecutorImage(cluster)
	if err != nil {
		return "", fmt.Errorf("failed to determine pre-upgrade snapshot executor image: %w", err)
	}
	if image == "" || !security.IsOperatorImageVerificationEnabled(cluster) {
		return "", nil
	}

	verifyCtx, cancel := context.WithTimeout(ctx, constants.ImageVerificationTimeout)
	defer cancel()
	digest, err := security.VerifyOperatorImageForCluster(verifyCtx, m.operatorImageVerifier, cluster, image)
	if err == nil {
		logger.V(1).Info("Operator image verified successfully", "digest", digest)
		return digest, nil
	}

	const failure = "pre-upgrade backup executor image verification failed"
	if security.FailurePolicy(cluster.Spec.OperatorImageVerification) == constants.ImageVerificationFailurePolicyBlock {
		return "", operatorerrors.WithReason(constants.ReasonPreUpgradeBackupImageVerificationFailed,
			fmt.Errorf(failure+" (policy=Block): %w", err))
	}
	logger.Error(err, failure+" but proceeding due to Warn policy", "image", image)
	return "", nil
}

func (m *Manager) buildPreUpgradeBackupJob(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
	verifiedExecutorDigest string,
) (*batchv1.Job, error) {
	job, err := m.backupRuntime.BuildPreUpgradeJob(ctx, cluster, portbackup.JobBuildOptions{
		JobName:                jobName,
		TargetStatefulSetName:  portworkload.StableVoterStatefulSetName(cluster),
		FilenamePrefix:         constants.BackupTypePreUpgrade,
		VerifiedExecutorDigest: verifiedExecutorDigest,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to build backup job: %w", err)
	}

	// Keep the result until the operator records success or retires this Job.
	job.Spec.TTLSecondsAfterFinished = nil
	// Keep retry accounting on the Job, including across controller restarts.
	job.Spec.BackoffLimit = ptr.To(int32(upgrade.DefaultMaxPreUpgradeBackupRetries))

	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, m.scheme); err != nil {
		return nil, fmt.Errorf("failed to prepare backup Job ownership: %w", err)
	}

	return job, nil
}
