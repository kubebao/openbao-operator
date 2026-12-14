package rolling

import (
	"context"
	"errors"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

type upgradeFailureDetails struct {
	FirstFailure bool
	Reason       string
	Message      string
}

func resolveUpgradeFailure(cluster *openbaov1alpha1.OpenBaoCluster, defaultReason string, defaultMessage string) upgradeFailureDetails {
	details := upgradeFailureDetails{
		FirstFailure: true,
		Reason:       defaultReason,
		Message:      defaultMessage,
	}
	if cluster == nil {
		return details
	}

	if cluster.Status.Upgrade != nil {
		details.FirstFailure = upgrade.UpgradeFailureAt(cluster.Status.Upgrade) == nil
	}

	if cluster.Status.Upgrade == nil || !upgrade.UpgradeFailed(cluster.Status.Upgrade) {
		core.SetUpgradeFailed(&cluster.Status, defaultReason, defaultMessage)
	}

	if cluster.Status.Upgrade != nil {
		if reason := upgrade.UpgradeFailureReason(cluster.Status.Upgrade); reason != "" {
			details.Reason = reason
		}
		if message := upgrade.UpgradeFailureMessage(cluster.Status.Upgrade); message != "" {
			details.Message = message
		}
	}

	return details
}

func (m *Manager) recordUpgradeFailure(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	observed *openbaov1alpha1.UpgradeProgress,
	metrics *upgrade.Metrics,
	strategy string,
	defaultReason string,
	defaultMessage string,
	patchErrorLog string,
) {
	details := resolveUpgradeFailure(cluster, defaultReason, defaultMessage)
	if err := m.patchUpgradeStatus(ctx, cluster, observed); err != nil {
		logger.Error(err, patchErrorLog)
		// A saved failure puts the next pass into the retry wait. This pass
		// still needs to report it even if the subsequent read failed.
		if !errors.Is(err, adminops.ErrStatusReadBack) {
			return
		}
	}

	if metrics != nil {
		metrics.SetStatus(upgrade.UpgradeStatusFailed)
	}

	if details.FirstFailure {
		if metrics != nil {
			metrics.IncrementFailure(strategy)
		}
		logging.LogAuditEvent(logger, logging.EventUpgradeFailed, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"strategy":          strategy,
			"reason":            details.Reason,
		})
		m.emitWarningEvent(cluster, details.Reason, upgrade.MessageUpgradeFailed, details.Message)
	}
}
