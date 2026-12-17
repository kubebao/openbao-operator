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
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// A snapshot protects the start of the rollout. After the first replacement a
// second Job would capture a different cluster. Retargeting clears the entire
// upgrade checkpoint before this check, while a retry keeps the original backup.
func (m *Manager) prepareRollingSnapshot(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, bool, error) {
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot {
		return "", true, nil
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.PreUpgradeSnapshotJobName != "" {
		if progress.TargetVersion != cluster.Spec.Version {
			return "", false, rollingAttemptChanged()
		}
		if _, ok := snapshotGeneration(cluster, progress.PreUpgradeSnapshotJobName); !ok {
			return "", false, fmt.Errorf("invalid pre-upgrade snapshot Job name in the rolling upgrade checkpoint")
		}
		return progress.PreUpgradeSnapshotJobName, true, nil
	}
	if cluster.Status.Upgrade != nil && portworkload.SameServerVersion(cluster) {
		// An opt-in after release cannot capture the original cluster.
		held, err := m.snapshotBeforeFirstRelease(ctx, cluster)
		if err != nil || !held {
			return "", err == nil, err
		}
	}
	ready, err := m.handlePreUpgradeSnapshot(ctx, logger, cluster)
	if err != nil || !ready || !portworkload.SameServerVersion(cluster) {
		return "", ready, err
	}
	return m.backupJobName(cluster), true, nil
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
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		if obj.UID != cluster.UID || obj.Generation != cluster.Generation || obj.Spec.Version != progress.TargetVersion ||
			obj.DeletionTimestamp != nil || progress.CompletedAt != nil || progress.PreUpgradeSnapshotJobName != "" ||
			!equality.Semantic.DeepEqual(obj.Status.Upgrade, progress) {
			return rollingAttemptChanged()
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
	return confirmSnapshotCheckpoint(current, name)
}

// A full checkpoint can outlive a partition change. Check the live voters
// when retry preparation has already replaced the partition with OnDelete.
func (m *Manager) snapshotBeforeFirstRelease(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	progress := cluster.Status.Upgrade
	if progress.CurrentPartition == 0 || len(progress.CompletedPods) != 0 {
		return false, nil
	}
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return false, err
	}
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
// A plan alone does not release a voter. A new Pod UID on the planned
// revision proves replacement even after another template correction.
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
		if pod.UID == "" || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) || revision == "" {
			return false, fmt.Errorf("%w: cannot confirm voter %s before a retry snapshot", errPartitionRetry, key.Name)
		}
		if (distinctUpdate && revision == sts.Status.UpdateRevision) || (sameAttempt && plan.observesReplacement(sts, pod)) {
			return false, nil
		}
		if revision != sts.Status.CurrentRevision {
			return false, fmt.Errorf("%w: cannot confirm revision of voter %s before a retry snapshot", errPartitionRetry, key.Name)
		}
	}
	return true, nil
}

func confirmSnapshotCheckpoint(progress *openbaov1alpha1.UpgradeProgress, name string) error {
	if progress.PreUpgradeSnapshotJobName != name {
		return fmt.Errorf("rolling snapshot checkpoint was not persisted; install the matching OpenBaoCluster CRD")
	}
	return nil
}

// handlePreUpgradeSnapshot checks if preUpgradeSnapshot is enabled and triggers a backup if needed.
// Returns true if the snapshot is complete (or disabled), false if it is in progress (created or running).
// Returns an error if backup fails, which will block the upgrade.
func (m *Manager) handlePreUpgradeSnapshot(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot {
		logger.V(1).Info("Pre-upgrade snapshot is not enabled")
		return true, nil
	}

	if err := m.validatePreUpgradeSnapshotPrerequisites(ctx, cluster); err != nil {
		return false, err
	}

	job, err := m.findExistingPreUpgradeBackupJob(ctx, cluster)
	if err != nil {
		return false, fmt.Errorf("failed to check for existing pre-upgrade backup job: %w", err)
	}
	if job != nil {
		return m.reconcileExistingPreUpgradeBackupJob(ctx, logger, cluster, job)
	}

	return m.createPreUpgradeBackupJob(ctx, logger, cluster)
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
