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
	target := portworkload.RollingInputsFor(cluster)
	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, target.Version); err != nil {
		return err
	}
	if err := upgrade.ValidateImageRefMatchesVersion(target.Version, target.Image); err != nil {
		return err
	}

	return m.verifyClusterHealth(ctx, logger, cluster)
}
