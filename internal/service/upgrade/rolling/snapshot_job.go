package rolling

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

// findExistingPreUpgradeBackupJob finds an existing pre-upgrade backup job for this cluster.
// It returns nil when the current generation has no Job.
func (m *Manager) findExistingPreUpgradeBackupJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*batchv1.Job, error) {
	expectedJobName := m.backupJobName(cluster)
	job, err := opslifecycle.ReadManagedJob(ctx, m.jobReader(), types.NamespacedName{
		Name:      expectedJobName,
		Namespace: cluster.Namespace,
	}, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "observe pre-upgrade backup")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get backup job %s: %w", expectedJobName, err)
	}

	return job, nil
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
	if job.Spec.TTLSecondsAfterFinished != nil || !kube.JobSucceeded(job) {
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

// countFailedPreUpgradeBackupJobs counts failed pre-upgrade backup jobs that belong
// to the current upgrade attempt name family (expected name and optional suffixes).
func (m *Manager) countFailedPreUpgradeBackupJobs(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, expectedJobName string) (int, error) {
	jobList := &batchv1.JobList{}
	if err := m.jobReader().List(ctx, jobList, client.InNamespace(cluster.Namespace), snapshotLabels(cluster)); err != nil {
		return 0, fmt.Errorf("failed to list backup jobs: %w", err)
	}

	count := 0
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if !isCurrentAttemptPreUpgradeBackupJobName(job.Name, expectedJobName) {
			continue
		}
		if err := opslifecycle.RequireManagedJobOwner(
			"count failed pre-upgrade backup",
			job,
			cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
		); err != nil {
			return 0, err
		}
		if kube.JobFailed(job) {
			count++
		}
	}
	return count, nil
}

func isCurrentAttemptPreUpgradeBackupJobName(name string, expected string) bool {
	name = strings.TrimSpace(name)
	expected = strings.TrimSpace(expected)
	if name == "" || expected == "" {
		return false
	}
	if name == expected {
		return true
	}
	return strings.HasPrefix(name, expected+"-")
}

// deletePreUpgradeBackupJob deletes a specific pre-upgrade backup job.
func (m *Manager) deletePreUpgradeBackupJob(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
) error {
	job, err := opslifecycle.ReadManagedJob(ctx, m.jobReader(), types.NamespacedName{
		Name:      jobName,
		Namespace: cluster.Namespace,
	}, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "delete pre-upgrade backup")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil // Already deleted
		}
		return fmt.Errorf("failed to get job: %w", err)
	}

	// Use propagation policy to delete pods as well
	propagation := metav1.DeletePropagationBackground
	if err := m.client.Delete(ctx, job, &client.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &job.UID},
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete job: %w", err)
	}

	return nil
}
