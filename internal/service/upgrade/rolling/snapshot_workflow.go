package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// A snapshot protects the start of the rollout. After the first replacement a
// second Job would capture a different cluster. Retargeting clears the entire
// upgrade checkpoint before this check, while a retry keeps the original backup.
func (m *Manager) prepareRollingSnapshot(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, bool, error) {

	if cluster.Status.Upgrade != nil {
		if err := m.acceptLateSnapshot(ctx, cluster); err != nil {
			return "", false, err
		}
	}
	p := cluster.Status.RollingPreparation()
	if p == nil || p.SnapshotJob == "" {
		// Old controllers could leave a worker running across a schedule
		// edit. A receipt, an opt-out or a lost source cannot stop that Job.
		if err := m.checkSnapshotWorkers(ctx, cluster, ""); err != nil {
			return "", false, err
		}
		return m.snapshotReceipt(ctx, cluster)
	}
	keep, err := m.keepPreparedSnapshot(ctx, cluster, p)
	if err != nil || !keep {
		return "", false, err
	}
	p = cluster.Status.RollingPreparation()
	if !p.SnapshotComplete {
		return m.reconcileRollingSnapshotJob(ctx, logger, cluster, p)
	}
	if p.SnapshotUID == "" {
		return "", false, rollingAttemptChanged()
	}
	return p.SnapshotJob, true, nil
}

// Without a reservation, only a recorded receipt can satisfy a required
// snapshot. An opt-in after the first voter moves cannot protect the start.
func (m *Manager) snapshotReceipt(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, bool, error) {
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot {
		return "", true, nil
	}
	progress := cluster.Status.Upgrade
	if progress == nil || progress.TargetVersion != portworkload.RollingInputsFor(cluster).Version {
		return "", false, rollingAttemptChanged()
	}
	if progress.PreUpgradeSnapshotJobName == "" {
		return "", true, nil
	}
	if !validSnapshotReceipt(cluster, progress) {
		return "", false, fmt.Errorf("invalid pre-upgrade snapshot Job name in the rolling upgrade checkpoint")
	}
	if err := m.bindRecordedSnapshot(ctx, cluster); err != nil {
		return "", false, err
	}
	return progress.PreUpgradeSnapshotJobName, true, nil
}

func (m *Manager) reconcileRollingSnapshotJob(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	p *openbaov1alpha1.RollingPreparation,
) (string, bool, error) {
	if err := m.validatePreUpgradeSnapshotPrerequisites(ctx, cluster); err != nil {
		return "", false, err
	}
	job, err := m.preparedSnapshot(ctx, cluster, p)
	if err != nil {
		return "", false, fmt.Errorf("failed to check for existing pre-upgrade backup job: %w", err)
	}
	if job == nil {
		return "", false, m.createPreUpgradeBackupJob(ctx, logger, cluster)
	}
	terminal := kube.JobTerminalCondition(job)
	failed := terminal == batchv1.JobFailed
	if retry := upgrade.PendingRequests(cluster).Retry; failed && retry != "" && retry != p.SnapshotRetry {
		// Persist the replacement and request together before creating a new worker.
		if err := m.replaceSnapshot(ctx, cluster, p, p.TargetHash, p.SnapshotPolicy); err != nil {
			return "", false, err
		}
		return "", false, m.createPreUpgradeBackupJob(ctx, logger, cluster)
	}
	if err := m.setSnapshotCleanup(ctx, job, keepSnapshot); err != nil {
		return "", false, err
	}
	if failed {
		return "", false, m.recordFailedPreUpgradeBackupJob(logger, cluster, job.Name)
	}
	ready := terminal == batchv1.JobComplete
	if ready {
		m.recordSuccessfulPreUpgradeBackupJob(logger, cluster, job.Name)
	}
	if err := m.saveSnapshotObservation(ctx, cluster, job, ready); err != nil || !ready {
		return "", false, err
	}
	return job.Name, true, nil
}

// An older checkpoint or an upgrade that enabled snapshots after start can
// lack a receipt. Keep the Job until the same attempt has saved its result.
func (m *Manager) recordResumedSnapshot(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) error {
	progress := cluster.Status.Upgrade
	if name == "" || progress.PreUpgradeSnapshotJobName == name {
		return nil
	}
	p := cluster.Status.RollingPreparation()
	if progress.CompletedAt != nil || progress.PreUpgradeSnapshotJobName != "" || p == nil {
		return rollingAttemptChanged()
	}
	source, err := m.snapshotSource(ctx, cluster)
	if err != nil {
		return err
	}
	if err := checkPreparedPublication(p, source, name); err != nil {
		return err
	}
	refreshDeadline, err := m.canRefreshDeadline(ctx, cluster)
	if err != nil {
		return err
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if err := confirmRollingStart(cluster, obj); err != nil {
			return err
		}
		if portworkload.RollingInputsFor(obj).Version != progress.TargetVersion {
			return rollingAttemptChanged()
		}
		obj.Status.SetRollingPreparation(nil)
		obj.Status.Upgrade.PreUpgradeSnapshotJobName = name
		if refreshDeadline {
			now := metav1.Now()
			obj.Status.Upgrade.StartedAt = &now
		}
		return nil
	}); err != nil {
		return fmt.Errorf("record pre-upgrade snapshot: %w", err)
	}
	current := cluster.Status.Upgrade
	if current == nil || current.ExecutionID != progress.ExecutionID || current.TargetVersion != progress.TargetVersion {
		return rollingAttemptChanged()
	}
	return confirmSnapshotCheckpoint(&cluster.Status, name)
}

// A legacy step-down Job needs the original start time to prove which
// attempt created it. A sole voter never steps down.
func (m *Manager) canRefreshDeadline(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	progress := cluster.Status.Upgrade
	if progress.ExecutionID != "" || progress.CurrentPartition <= 1 {
		return true, nil
	}
	pod := portworkload.StableVoterPodName(cluster, progress.CurrentPartition-1)
	job, err := m.readStepDownJob(ctx, cluster, pod)
	return job == nil, err
}

// A full checkpoint can outlive a partition change. Check the live voters
// when retry preparation has already replaced the partition with OnDelete.
func (m *Manager) snapshotSource(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	progress := c.Status.Upgrade
	p := c.Status.RollingPreparation()
	moved := progress.CurrentPartition == 0 || len(progress.CompletedPods) != 0
	if p == nil && moved {
		return nil, nil
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return nil, err
	}
	if p != nil && (string(sts.UID) != p.PoolUID || !snapshotBelongsTo(p, c)) {
		return nil, rollingAttemptChanged()
	}
	if moved {
		return nil, nil
	}
	held, err := m.snapshotHeld(ctx, c, sts, replicas)
	if !held || err != nil {
		return nil, err
	}
	return sts, nil
}

func (m *Manager) snapshotHeld(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) (bool, error) {
	progress := cluster.Status.Upgrade
	if progress.CurrentPartition < 0 || progress.CurrentPartition > replicas {
		return false, fmt.Errorf("%w: cannot confirm voter partition for pre-upgrade snapshot", errPartitionRetry)
	}
	strategy := sts.Spec.UpdateStrategy
	if progress.Failure != nil && strategy.Type == appsv1.OnDeleteStatefulSetStrategyType &&
		sts.Annotations[constants.AnnotationVoterRetryHold] == voterRetryHoldValue {
		if progress.CurrentPartition < replicas {
			return false, nil
		}
		held, err := portworkload.VoterRetryStartedBeforeRelease(progress, sts)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errPartitionRetry, err)
		}
		if !held {
			return false, nil
		}
		return m.retryBeforeFirstReplacement(ctx, cluster, sts, replicas)
	}
	update := strategy.RollingUpdate
	if strategy.Type != appsv1.RollingUpdateStatefulSetStrategyType || update == nil ||
		update.Partition == nil || *update.Partition < 0 || *update.Partition > replicas {
		return false, fmt.Errorf("%w: cannot confirm voter partition for pre-upgrade snapshot", errPartitionRetry)
	}
	return progress.CurrentPartition == replicas && *update.Partition == replicas, nil
}

// Recheck before starting a Job and again before recording its result.
// A plan alone does not release a voter. Check the planned Pod identities
// even when a later correction has changed the update revision.
func (m *Manager) retryBeforeFirstReplacement(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) (bool, error) {
	plan, found, err := readRetryResetPlan(sts)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	if !found || !plan.sameAttempt(retryResetIdentity(cluster, sts)) {
		plan = retryResetPlan{}
	} else if err := validateRetryResetPlan(sts, plan); err != nil {
		return false, fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	if plan.PriorReplacement {
		return false, nil
	}
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" {
		return false, fmt.Errorf("%w: waiting for the voter revisions before a retry snapshot", errPartitionRetry)
	}
	// A correction can restore the original template. If the revisions
	// match, only the retry plan can distinguish a replacement by UID.
	distinctUpdate := sts.Status.UpdateRevision != sts.Status.CurrentRevision
	for ordinal := range replicas {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod, err := m.readRetryResetVoter(ctx, sts, name, true)
		if err != nil {
			return false, fmt.Errorf("%w: observe voter %s before a retry snapshot: %w", errPartitionRetry, name, err)
		}
		revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
		if (distinctUpdate && revision == sts.Status.UpdateRevision) || plan.observesReplacement(pod) {
			return false, nil
		}
		if revision != sts.Status.CurrentRevision {
			return false, fmt.Errorf("%w: cannot confirm revision of voter %s before a retry snapshot", errPartitionRetry, name)
		}
	}
	return true, nil
}

func confirmSnapshotCheckpoint(status *openbaov1alpha1.OpenBaoClusterStatus, name string) error {
	if status.RollingPreparation() != nil || status.Upgrade == nil || status.Upgrade.PreUpgradeSnapshotJobName != name {
		return fmt.Errorf("rolling snapshot checkpoint was not persisted; install the matching OpenBaoCluster CRD")
	}
	return nil
}

func (m *Manager) validatePreUpgradeSnapshotPrerequisites(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return snapshot.ValidatePreUpgradeSnapshotPrerequisites(ctx, m.client, cluster, snapshot.ValidationOptions{
		MissingBackupMessage:  "backup configuration is required when preUpgradeSnapshot is enabled",
		RequireEndpoint:       false,
		RequireTokenSecret:    true,
		NetworkErrorMessage:   "hardened profile with pre-upgrade snapshots enabled requires explicit spec.network.egressRules so backup Jobs can reach the object storage endpoint",
		AuthenticationMessage: "backup authentication is required: either jwtAuthRole or tokenSecretRef must be set",
	})
}
