package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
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
	if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob != "" {
		keep, err := m.keepPreparedSnapshot(ctx, cluster, p)
		if err != nil || !keep {
			return "", false, err
		}
		p = cluster.Status.RollingPreparation()
		if p.SnapshotComplete {
			if p.SnapshotUID == "" {
				return "", false, rollingAttemptChanged()
			}
			return p.SnapshotJob, true, nil
		}
		return m.reconcileRollingSnapshotJob(ctx, logger, cluster)
	}
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot {
		return "", true, nil
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.PreUpgradeSnapshotJobName != "" {
		if progress.TargetVersion != cluster.Spec.Version {
			return "", false, rollingAttemptChanged()
		}
		if !validSnapshotReceipt(cluster, progress) {
			return "", false, fmt.Errorf("invalid pre-upgrade snapshot Job name in the rolling upgrade checkpoint")
		}
		if err := m.bindRecordedSnapshot(ctx, cluster); err != nil {
			return "", false, err
		}
		return progress.PreUpgradeSnapshotJobName, true, nil
	}
	if cluster.Status.Upgrade != nil {
		// An opt-in after release cannot capture the original cluster.
		held, err := m.snapshotBeforeFirstRelease(ctx, cluster)
		if err != nil || !held {
			return "", err == nil, err
		}
	}
	return m.reconcileRollingSnapshotJob(ctx, logger, cluster)
}

func (m *Manager) reconcileRollingSnapshotJob(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (string, bool, error) {
	if err := m.validatePreUpgradeSnapshotPrerequisites(ctx, cluster); err != nil {
		return "", false, err
	}
	job, name, err := m.selectSnapshotJob(ctx, cluster)
	if err != nil {
		return "", false, fmt.Errorf("failed to check for existing pre-upgrade backup job: %w", err)
	}
	if job == nil {
		return "", false, m.createPreUpgradeBackupJob(ctx, logger, cluster, name)
	}
	if p := cluster.Status.RollingPreparation(); p != nil && snapshot.JobStateFromBatchJob(job) == snapshot.JobStateFailed {
		if retry := upgrade.PendingRequests(cluster).Retry; retry != "" && retry != p.SnapshotRetry {
			// A new request can retry storage after the Job exhausts its own
			// attempts. Persist its name and request together before creating it.
			if err := m.replaceSnapshot(ctx, cluster, p, p.TargetHash, p.SnapshotPolicy); err != nil {
				return "", false, err
			}
			return "", false, m.createPreUpgradeBackupJob(ctx, logger, cluster, cluster.Status.RollingPreparation().SnapshotJob)
		}
	}
	ready, err := m.reconcileExistingPreUpgradeBackupJob(ctx, logger, cluster, job)
	if err == nil {
		err = m.saveSnapshotObservation(ctx, cluster, job, ready)
	}
	if !ready || err != nil {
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
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	beforeFirstRelease, err := m.snapshotBeforeFirstRelease(ctx, cluster)
	if err != nil {
		return err
	}
	if !beforeFirstRelease {
		return rollingAttemptChanged()
	}
	// Only a legacy step-down Job needs the original start time to prove
	// which attempt created it. A sole voter never steps down.
	refreshDeadline := true
	if progress.ExecutionID == "" && progress.CurrentPartition > 1 {
		pod := portworkload.StableVoterPodName(cluster, progress.CurrentPartition-1)
		job, err := m.readStepDownJob(ctx, cluster, pod)
		if err != nil {
			return err
		}
		refreshDeadline = job == nil
	}
	if err := m.commitProgress(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != cluster.UID || obj.Generation != cluster.Generation || upgrade.RollingExecution(obj).Spec.Version != progress.TargetVersion ||
			obj.DeletionTimestamp != nil || progress.CompletedAt != nil || progress.PreUpgradeSnapshotJobName != "" ||
			!equality.Semantic.DeepEqual(obj.Status.Upgrade, progress) {
			return rollingAttemptChanged()
		}
		if p := cluster.Status.RollingPreparation(); p != nil {
			if err := confirmRollingStart(cluster, obj); err != nil {
				return err
			}
			if !snapshotBelongsTo(p, progress) || p.SnapshotJob != name || !p.SnapshotComplete || p.SnapshotStopping || p.SnapshotUID == "" {
				return rollingAttemptChanged()
			}
			obj.Status.SetRollingPreparation(nil)
		}
		obj.Status.Upgrade.PreUpgradeSnapshotJobName = name
		if refreshDeadline {
			now := metav1.Now()
			obj.Status.Upgrade.StartedAt = &now
		}
		return nil
	}, adminops.ForceOwnershipOnConflict); err != nil {
		return fmt.Errorf("record pre-upgrade snapshot: %w", err)
	}
	current := cluster.Status.Upgrade
	if current == nil || current.ExecutionID != progress.ExecutionID || current.TargetVersion != progress.TargetVersion {
		return rollingAttemptChanged()
	}
	return confirmSnapshotCheckpoint(&cluster.Status, name)
}

// A full checkpoint can outlive a partition change. Check the live voters
// when retry preparation has already replaced the partition with OnDelete.
func (m *Manager) snapshotBeforeFirstRelease(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	sts, err := m.snapshotSource(ctx, cluster)
	return sts != nil, err
}

func (m *Manager) snapshotSource(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	progress := c.Status.Upgrade
	if progress.CurrentPartition == 0 || len(progress.CompletedPods) != 0 {
		return nil, nil
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return nil, err
	}
	held, err := m.snapshotHeld(ctx, c, sts, replicas)
	if !held || err != nil {
		return nil, err
	}
	return sts, nil
}

func (m *Manager) snapshotHeld(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) (bool, error) {
	progress := cluster.Status.Upgrade
	if sts.DeletionTimestamp != nil ||
		!resourceownership.HasExactControllerOwnerReference(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) ||
		progress.CurrentPartition < 0 || progress.CurrentPartition > replicas {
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
	sameAttempt := found && plan.sameAttempt(retryResetIdentity(cluster, sts))
	if sameAttempt {
		if err := validateRetryResetPlan(sts, plan); err != nil {
			return false, fmt.Errorf("%w: %w", errPartitionRetry, err)
		}
		if plan.PriorReplacement {
			return false, nil
		}
	}
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" {
		return false, fmt.Errorf("%w: waiting for the voter revisions before a retry snapshot", errPartitionRetry)
	}
	// A correction can restore the original template. If the revisions
	// match, only the retry plan can distinguish a replacement by UID.
	distinctUpdate := sts.Status.UpdateRevision != sts.Status.CurrentRevision
	for ordinal := range replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		if err := m.jobReader().Get(ctx, key, pod); err != nil {
			return false, fmt.Errorf("%w: observe voter before a retry snapshot: %w", errPartitionRetry, err)
		}
		revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
		if !retryVoterIdentified(sts, pod) {
			return false, fmt.Errorf("%w: cannot confirm voter %s before a retry snapshot", errPartitionRetry, key.Name)
		}
		if (distinctUpdate && revision == sts.Status.UpdateRevision) || (sameAttempt && plan.observesReplacement(pod)) {
			return false, nil
		}
		if revision != sts.Status.CurrentRevision {
			return false, fmt.Errorf("%w: cannot confirm revision of voter %s before a retry snapshot", errPartitionRetry, key.Name)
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
