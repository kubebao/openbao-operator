package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// An older controller could advance after leadership moved while the Job
// was still running. A subsequent replica edit does not retire that Job.
func attemptOrdinals(progress *api.UpgradeProgress) []int32 {
	seen := make(map[int32]struct{})
	ordinals := make([]int32, 0, 1+len(progress.CompletedPods))
	add := func(ordinal int32) {
		if ordinal < 0 {
			return
		}
		if _, ok := seen[ordinal]; ok {
			return
		}
		seen[ordinal] = struct{}{}
		ordinals = append(ordinals, ordinal)
	}

	if progress.CurrentPartition > 0 {
		add(progress.CurrentPartition - 1)
	}
	for _, ordinal := range progress.CompletedPods {
		add(ordinal)
	}

	return ordinals
}

func (m *Manager) readStepDownJob(ctx context.Context, cluster *api.OpenBaoCluster, pod string) (*batchv1.Job, error) {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: rollingStepDownJobName(cluster, pod)}
	job, err := opslifecycle.ReadManagedJob(ctx, m.jobReader(), key, cluster, api.GroupVersion.WithKind("OpenBaoCluster"), "observe rolling step-down")
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get step-down Job %s: %w", key, err)
	}
	return job, nil
}

// A leadership change can precede Job completion. Only an absent or terminal
// Job lets the rollout advance, even if the Pod has already been replaced.
func (m *Manager) observeStepDown(ctx context.Context, cluster *api.OpenBaoCluster, pod string, metrics *upgrade.Metrics) (*batchv1.Job, bool, error) {
	job, err := m.readStepDownJob(ctx, cluster, pod)
	if operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsTransientConnection(err) {
		return nil, false, fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	if err != nil || job == nil {
		return nil, err == nil, err
	}
	if err := upgrade.ValidateRollingStepDownJob(cluster, job, upgrade.RollingStepDownRunID(cluster, pod)); err != nil {
		return nil, false, err
	}
	if stepDownOutcome(job) != "" {
		return job, true, nil
	}
	if !job.CreationTimestamp.IsZero() {
		if err := failUpgradeIfTimestampTimeout(cluster, &job.CreationTimestamp, stepDownTimeout(pod)); err != nil {
			metrics.IncrementStepDownFailures()
			return nil, false, err
		}
	}
	return job, false, nil
}

// Counters and interim conditions alone cannot establish that the executor stopped.
func stepDownOutcome(job *batchv1.Job) batchv1.JobConditionType {
	if job.Status.Active != 0 || (job.Status.Terminating != nil && *job.Status.Terminating != 0) {
		return ""
	}
	var outcome batchv1.JobConditionType
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue || (condition.Type != batchv1.JobComplete && condition.Type != batchv1.JobFailed) {
			continue
		}
		if outcome != "" && outcome != condition.Type {
			return ""
		}
		outcome = condition.Type
	}
	return outcome
}

func (m *Manager) retireStepDownJobs(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, action upgradeAction) error {
	progress := cluster.Status.Upgrade
	for _, ordinal := range attemptOrdinals(progress) {
		pod := portworkload.StableVoterPodName(cluster, ordinal)
		job, err := m.readStepDownJob(ctx, cluster, pod)
		if err != nil {
			return err
		}
		if job == nil {
			continue
		}
		// Keep terminal evidence unless replacing the current target on a retry
		// or retarget, where older operators reused the same Job name.
		replace := (action == upgradeRetry || action == upgradeRetarget) && ordinal == progress.CurrentPartition-1
		if !replace && stepDownOutcome(job) != "" {
			continue
		}
		runID := upgrade.RollingStepDownRunID(cluster, pod)
		if action != upgradeWaitForRetry && legacyCleanupRetry(cluster) != "" {
			err = upgrade.ValidateRollingStepDownIdentity(job, runID)
		} else {
			err = upgrade.ValidateRollingStepDownJob(cluster, job, runID)
		}
		if err != nil {
			return err
		}
		if err := m.retireStepDownJob(ctx, logger, cluster, job); err != nil {
			return err
		}
		logger.Info("Retired rolling step-down Job", "job", job.Name, "pod", pod)
	}
	return nil
}

func (m *Manager) retireStepDownJob(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, job *batchv1.Job) error {
	progress := cluster.Status.Upgrade
	checkAttempt := func(live *api.OpenBaoCluster) error {
		if live.UID != cluster.UID || live.Generation != cluster.Generation || live.DeletionTimestamp != nil || live.Spec.Paused {
			return rollingAttemptChanged()
		}
		if legacyCleanupRetry(live) != legacyCleanupRetry(cluster) ||
			portworkload.StableVoterRevision(live) != portworkload.StableVoterRevision(cluster) ||
			!equality.Semantic.DeepEqual(live.Status.Upgrade, progress) ||
			(progress.CompletedAt != nil && live.Status.CurrentVersion != progress.TargetVersion) {
			return rollingAttemptChanged()
		}
		return nil
	}
	// Completion runs before normal lock acquisition. A restore may have
	// taken over the lock since the controller recorded the checkpoint.
	if progress.CompletedAt != nil && !core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		lock, err := core.AcquireUpgradeLockWithReaderIf(ctx, m.jobReader(), m.client, logger, cluster,
			"retire completed upgrade step-down", checkAttempt)
		if err != nil {
			return fmt.Errorf("acquire lock for rolling upgrade cleanup: %w", err)
		}
		if lock.Blocked {
			return lock.LockErr
		}
	}
	jobKey := client.ObjectKeyFromObject(job)
	if job.DeletionTimestamp == nil {
		live := &api.OpenBaoCluster{}
		if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
			return fmt.Errorf("confirm rolling upgrade before retiring %s: %w", jobKey, err)
		}
		if err := checkAttempt(live); err != nil {
			return err
		}
		if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) {
			return rollingAttemptChanged()
		}
		if err := m.client.Delete(ctx, job, client.Preconditions{UID: &job.UID, ResourceVersion: &job.ResourceVersion},
			client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) {
				return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("step-down Job changed before retirement: %w", err))
			}
			return fmt.Errorf("failed to retire step-down Job %s/%s: %w", cluster.Namespace, job.Name, err)
		}
	}
	if err := m.jobReader().Get(ctx, jobKey, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		if err != nil {
			return fmt.Errorf("failed to confirm step-down Job retirement: %w", err)
		}
		return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("waiting for step-down Job %s/%s and its Pods to terminate", cluster.Namespace, job.Name))
	}

	return nil
}
