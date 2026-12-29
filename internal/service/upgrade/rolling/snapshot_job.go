package rolling

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// findExistingPreUpgradeBackupJob finds an existing pre-upgrade backup job for this cluster.
// It returns nil when the current generation has no Job.
func (m *Manager) findExistingPreUpgradeBackupJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*batchv1.Job, error) {
	return snapshot.ReadJob(ctx, m.jobReader(), cluster, m.backupJobName(cluster))
}

// backupJobName generates a deterministic name for a pre-upgrade backup job.
// The name is based on cluster generation to ensure idempotency per upgrade operation.
func (m *Manager) backupJobName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return snapshotJobPrefix(cluster) + strconv.FormatInt(cluster.Generation, 10)
}

func snapshotJobPrefix(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return "pre-upgrade-backup-" + cluster.Name + "-gen"
}

func snapshotGeneration(cluster *openbaov1alpha1.OpenBaoCluster, name string) (int64, bool) {
	suffix, ok := strings.CutPrefix(name, snapshotJobPrefix(cluster))
	generation, err := strconv.ParseInt(suffix, 10, 64)
	return generation, ok && err == nil && generation > 0 && generation <= cluster.Generation && strconv.FormatInt(generation, 10) == suffix
}

func snapshotLabels(cluster *openbaov1alpha1.OpenBaoCluster) client.MatchingLabels {
	return client.MatchingLabels{
		constants.LabelAppInstance:       cluster.Name,
		constants.LabelAppManagedBy:      constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:    cluster.Name,
		constants.LabelOpenBaoComponent:  constants.ComponentBackup,
		constants.LabelOpenBaoBackupType: constants.BackupTypePreUpgrade,
	}
}

// Use the Job watch cache to find candidates. Generations only increase for
// this cluster UID. An optimistic patch protects against Job replacement.
func (m *Manager) scheduleSnapshotCleanup(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if !cluster.Status.Initialized || cluster.Generation < 1 || cluster.DeletionTimestamp != nil {
		return nil
	}
	var jobs batchv1.JobList
	if err := m.client.List(ctx, &jobs, client.InNamespace(cluster.Namespace), snapshotLabels(cluster)); err != nil {
		return fmt.Errorf("list pre-upgrade snapshot Jobs for cleanup: %w", err)
	}
	var cleanupErr error
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.DeletionTimestamp != nil ||
			!resourceownership.HasManagedControllerOwnerProof(job, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
			continue
		}
		generation, ok := snapshotGeneration(cluster, job.Name)
		if !ok {
			continue
		}
		if generation == cluster.Generation {
			acknowledged, err := m.snapshotAcknowledged(ctx, cluster, job)
			if err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
			}
			if !acknowledged {
				continue
			}
		}
		action := expireSnapshot
		if generation < cluster.Generation && kube.JobTerminalCondition(job) == "" {
			action = stopSupersededSnapshot
		}
		if err := m.setSnapshotCleanup(ctx, job, action); client.IgnoreNotFound(err) != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func (m *Manager) snapshotAcknowledged(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) (bool, error) {
	if job.Spec.TTLSecondsAfterFinished != nil || kube.JobTerminalCondition(job) != batchv1.JobComplete {
		return false, nil
	}
	if progress := cluster.Status.Upgrade; progress != nil {
		return progress.PreUpgradeSnapshotJobName == job.Name, nil
	}
	// A legacy digest change can start with equal version strings. Check
	// the live publication before treating the checkpoint as retired.
	if cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion != cluster.Spec.Version {
		return false, nil
	}
	state, err := kube.ObservePrefixRollout(ctx, m.jobReader(), cluster)
	return err == nil && state == portworkload.PrefixUnchanged, err
}
