package rolling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		if !m.failureCheckpointSaved(ctx, cluster, err) {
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

// A failed read after an acknowledged write still allows reporting. If the
// write response was lost, verify the specific failure on the same cluster.
func (m *Manager) failureCheckpointSaved(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, writeErr error) bool {
	if errors.Is(writeErr, adminops.ErrStatusReadBack) {
		return true
	}
	if !errors.Is(writeErr, adminops.ErrStatusWriteUnconfirmed) || m.reader == nil || cluster.UID == "" {
		return false
	}
	var live openbaov1alpha1.OpenBaoCluster
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), &live); err != nil {
		return false
	}
	return sameFailureCheckpoint(cluster, &live)
}

func sameFailureCheckpoint(cluster, live *openbaov1alpha1.OpenBaoCluster) bool {
	if cluster.UID == "" || live.UID != cluster.UID || !upgrade.UpgradeFailed(cluster.Status.Upgrade) {
		return false
	}
	// Compare the API representation. metav1.Time loses fractional seconds
	// on the wire, including the time of this failure.
	want, err := json.Marshal(cluster.Status.Upgrade)
	if err != nil {
		return false
	}
	got, err := json.Marshal(live.Status.Upgrade)
	return err == nil && bytes.Equal(want, got)
}
