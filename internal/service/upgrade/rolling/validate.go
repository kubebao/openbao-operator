package rolling

import (
	"context"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// validateUpgrade performs pre-upgrade validation checks.
func (m *Manager) validateUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, cluster.Spec.Version); err != nil {
		return err
	}
	if err := upgrade.ValidateImageRefMatchesVersion(cluster.Spec.Version, cluster.Spec.Image); err != nil {
		return err
	}

	// New upgrades require a fully healthy cluster. In-progress upgrades use a
	// narrower gate so the target pod can be temporarily unavailable while the
	// controller waits for it to recover or time out.
	progress := cluster.Status.Upgrade
	if progress == nil {
		return m.verifyClusterHealth(ctx, logger, cluster)
	}

	if cluster.Spec.Upgrade != nil && cluster.Spec.Upgrade.PreUpgradeSnapshot &&
		progress.PreUpgradeSnapshotJobName == "" && portworkload.VersionPrefixDiffers(cluster) {
		held, err := m.snapshotBeforeFirstRelease(ctx, cluster)
		if err != nil {
			return err
		}
		if held {
			// Keep every resume health check. Until the snapshot receipt is
			// saved, the first voter's readiness clock has not started.
			cluster = cluster.DeepCopy()
			cluster.Status.Upgrade.StartedAt = nil
		}
	}
	return m.verifyResumeClusterHealth(ctx, logger, cluster)
}
