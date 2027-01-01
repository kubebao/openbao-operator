package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// A snapshot protects the start of the rollout. After the first replacement a
// second Job would capture a different cluster. Retargeting clears the entire
// upgrade checkpoint before this check, while a retry keeps the original backup.
func (m *Manager) prepareRollingSnapshot(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, bool, error) {

	p := cluster.Status.RollingPreparation()
	if p == nil && cluster.Spec.Upgrade != nil && cluster.Spec.Upgrade.PreUpgradeSnapshot {
		return "", false, rollingAttemptChanged()
	}
	if p == nil || p.SnapshotJob == "" {
		// Old controllers could leave a worker running across a schedule
		// edit. A receipt, an opt-out or a lost source cannot stop that Job.
		if err := m.checkSnapshotWorkers(ctx, cluster, ""); err != nil {
			return "", false, err
		}
		return "", true, nil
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
	if retry := upgrade.PendingRetry(cluster); failed && retry != "" && retry != p.SnapshotRetry {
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
