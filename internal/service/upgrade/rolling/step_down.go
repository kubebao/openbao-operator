package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

func (m *Manager) ensureTargetPodLeadershipTransferred(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
	target *corev1.Pod,
) (bool, error) {
	podName := target.Name
	if *sts.Spec.Replicas == 1 {
		logger.Info("Skipping leader step-down for single-replica rolling upgrade", "pod", podName)
		return true, nil
	}

	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return false, err
	}
	leaderPodName, err := m.currentLeaderPodByLabel(ctx, cluster)
	if err != nil {
		logger.Info("Unable to determine current leader from pod labels; attempting safe step-down", "error", err)
	}

	if leaderPodName != "" && leaderPodName != podName {
		_, settled, err := m.observeStepDown(ctx, cluster, podName)
		return settled, err
	}

	logger.Info("Initiating leader step-down before updating pod", "pod", podName, "currentLeader", leaderPodName)
	return m.stepDownLeader(ctx, logger, cluster, sts, target)
}

// currentLeaderPodByLabel returns the current leader from pod labels, if the
// label state is unambiguous.
func (m *Manager) currentLeaderPodByLabel(ctx context.Context, cluster *api.OpenBaoCluster) (string, error) {
	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return "", fmt.Errorf("failed to list pods: %w", err)
	}

	leader, _, err := raftops.FindLeaderPodByLabel(pods)
	return leader, err
}

// stepDownLeader advances the level-triggered leader step-down flow and lets
// the caller decide when to requeue.
func (m *Manager) stepDownLeader(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) (bool, error) {
	if cluster.Status.Upgrade == nil {
		return false, fmt.Errorf("upgrade state is nil")
	}
	if cluster.Status.Upgrade.ExecutionID == "" && (cluster.Status.Upgrade.StartedAt == nil || cluster.Status.Upgrade.StartedAt.IsZero()) {
		return false, fmt.Errorf("legacy rolling upgrade has no start time; set %s to a new value to retry", upgrade.RequestRetryFieldPath)
	}

	stepDownJob, settled, err := m.observeStepDown(ctx, cluster, target.Name)
	if err != nil || !settled {
		return false, err
	}
	if stepDownJob == nil {
		return m.startStepDown(ctx, logger, cluster, sts, target)
	}
	if kube.JobTerminalCondition(stepDownJob) == batchv1.JobFailed {
		metricsFor(cluster).IncrementStepDownFailures()
		return false, fmt.Errorf("step-down Job %s failed", stepDownJob.Name)
	}

	transferred, err := m.confirmStepDown(ctx, logger, cluster, target.Name, stepDownJob)
	if err != nil || !transferred {
		return false, err
	}
	logger.Info("Leadership transferred successfully", "previousLeader", target.Name)
	core.SetStepDownPerformed(&cluster.Status)
	logging.LogAuditEvent(logger, logging.EventStepDownCompleted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"pod":               target.Name,
	})
	return true, nil
}

func (m *Manager) startStepDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	sts *appsv1.StatefulSet, target *corev1.Pod,
) (bool, error) {
	podName := target.Name
	targetIsLeader, err := raftops.IsClusterPodLeader(ctx, m.client, m.clientFactory, cluster, podName, raftops.ClusterPodClientOptions{})
	if err != nil {
		logger.V(1).Info("Unable to confirm target pod leadership before step-down; will retry", "pod", podName, "error", err)
		return false, nil // Requeue
	}
	if !targetIsLeader {
		logger.V(1).Info("Skipping leader step-down because target pod is not leader", "pod", podName)
		return true, nil
	}

	jobs := upgrade.ExecutorJobs{Client: m.client, Reader: m.jobReader(), Scheme: m.scheme, ClientConfig: m.clientConfig, Verifier: m.operatorImageVerifier, Platform: m.Platform}
	beforeCreate := func(ctx context.Context) error {
		// The leadership probe can outlive the observed Pod or publication.
		// Check authority again before handing this voter to an executor.
		if err := m.checkReplacement(ctx, cluster, sts); err != nil {
			return err
		}
		live, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
		if err != nil {
			return err
		}
		if live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion {
			return fmt.Errorf("%w: voter publication changed during leader check", errPartitionRetry)
		}
		current, err := resourceapply.ReadVoter(ctx, m.jobReader(), live, podName)
		if err != nil {
			return fmt.Errorf("%w: recheck step-down target: %w", errPartitionRetry, err)
		}
		if current.UID != target.UID || current.ResourceVersion != target.ResourceVersion || current.DeletionTimestamp != nil {
			return fmt.Errorf("%w: voter %s changed during leader check", errPartitionRetry, podName)
		}
		metricsFor(cluster).IncrementStepDownTotal()

		logging.LogAuditEvent(logger, logging.EventStepDownStarted, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"pod":               podName,
			"target_version":    cluster.Status.Upgrade.TargetVersion,
			"from_version":      cluster.Status.Upgrade.FromVersion,
		})
		return nil
	}
	_, err = jobs.Ensure(ctx, logger, cluster, upgrade.RollingStepDownRunID(cluster, podName), beforeCreate)
	if err != nil {
		return false, fmt.Errorf("failed to ensure step-down Job: %w", err)
	}
	return false, nil
}

func (m *Manager) confirmStepDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	podName string, stepDownJob *batchv1.Job,
) (bool, error) {
	// Job succeeded - check if the pod we're about to restart is no longer leader.
	pod := &corev1.Pod{}
	if err := m.jobReader().Get(ctx, client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      podName,
	}, pod); err != nil {
		logger.V(1).Info("Error getting pod after step-down", "error", err)
		return false, nil // Requeue
	}

	stillLeader, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
	if err != nil {
		logger.V(1).Info("Invalid OpenBao leader label value after step-down", "error", err)
		return false, nil // Requeue
	}

	if present && !stillLeader {
		return true, nil
	}

	// Labels can lag behind reality; confirm leadership via the OpenBao API.
	caCert, err := raftops.LoadClusterCACert(ctx, m.client, cluster)
	if err != nil {
		logger.V(1).Info("CA certificate not available yet while checking leader transfer", "error", err)
		return false, nil // Requeue
	}

	apiClient, err := raftops.NewClusterPodClient(cluster, podName, caCert, m.clientFactory, raftops.ClusterPodClientOptions{})
	if err != nil {
		if operatorerrors.IsTransientConnection(err) {
			logger.V(1).Info("Transient connection error creating client while checking leader transfer", "error", err)
			return false, nil // Requeue
		}
		return false, fmt.Errorf("failed to create OpenBao client while checking leader transfer: %w", err)
	}

	isLeader, err := apiClient.IsLeader(ctx)
	if err != nil {
		logger.V(1).Info("Leader check failed after step-down; will retry", "pod", podName, "error", err)
		return false, nil // Requeue
	}
	if !isLeader {
		return true, nil
	}

	if err := checkStepDownDeadline(cluster, podName, stepDownJob); err != nil {
		return false, err
	}
	logger.V(1).Info("Waiting for leadership transfer", "pod", podName)
	return false, nil // Requeue
}

func rollingStepDownJobName(cluster *api.OpenBaoCluster, podName string) string {
	if cluster == nil {
		return ""
	}
	return upgrade.ExecutorJobName(cluster, upgrade.RollingStepDownRunID(cluster, podName))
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
func (m *Manager) observeStepDown(ctx context.Context, cluster *api.OpenBaoCluster, pod string) (*batchv1.Job, bool, error) {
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
	if kube.JobTerminalCondition(job) != "" {
		return job, true, nil
	}
	if err := checkStepDownDeadline(cluster, pod, job); err != nil {
		return nil, false, err
	}
	return job, false, nil
}

// The deadline starts when the Job is created. After success, apply it
// only if a fresh leadership check confirms the target still leads.
func checkStepDownDeadline(cluster *api.OpenBaoCluster, pod string, job *batchv1.Job) error {
	if job.CreationTimestamp.IsZero() {
		return nil
	}
	err := failUpgradeIfTimestampTimeout(cluster, &job.CreationTimestamp, stepDownTimeout(pod))
	if err != nil {
		metricsFor(cluster).IncrementStepDownFailures()
	}
	return err
}

// A checkpoint can outlive a controller that advanced when leadership
// changed. Wait for its executors before starting another operation.
func (m *Manager) previousStepDownsSettled(ctx context.Context, cluster *api.OpenBaoCluster) (bool, error) {
	for _, ordinal := range cluster.Status.Upgrade.CompletedPods {
		pod := portworkload.StableVoterPodName(cluster, ordinal)
		if _, settled, err := m.observeStepDown(ctx, cluster, pod); err != nil || !settled {
			return false, err
		}
	}
	return true, nil
}

// An older controller could advance after leadership moved while the Job
// was still running. A subsequent replica edit does not retire that Job.
func attemptOrdinals(progress *api.UpgradeProgress) []int32 {
	seen := make(map[int32]bool)
	ordinals := make([]int32, 0, len(progress.CompletedPods)+1)
	if progress.CurrentPartition > 0 {
		target := progress.CurrentPartition - 1
		ordinals = append(ordinals, target)
		seen[target] = true
	}
	for _, ordinal := range progress.CompletedPods {
		if ordinal >= 0 && !seen[ordinal] {
			seen[ordinal] = true
			ordinals = append(ordinals, ordinal)
		}
	}
	return ordinals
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
		if !replace && kube.JobTerminalCondition(job) != "" {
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
	checkAttempt := retirementGuard(cluster, legacyCleanupRetry(cluster))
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
		err := m.client.Delete(ctx, job, client.Preconditions{UID: &job.UID, ResourceVersion: &job.ResourceVersion},
			client.PropagationPolicy(metav1.DeletePropagationForeground))
		if apierrors.IsConflict(err) {
			return operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("step-down Job changed before retirement: %w", err))
		}
		if err := client.IgnoreNotFound(err); err != nil {
			return fmt.Errorf("failed to retire step-down Job %s: %w", jobKey, err)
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
