package backup

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

type backupPreconditionError struct {
	reason    string
	message   string
	eventType string
}

func (e *backupPreconditionError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func newBackupSkipError(message string) error {
	return &backupPreconditionError{
		reason:    ReasonBackupSkipped,
		message:   message,
		eventType: corev1.EventTypeNormal,
	}
}

func newBackupWarningError(reason, message string) error {
	return &backupPreconditionError{
		reason:    reason,
		message:   message,
		eventType: corev1.EventTypeWarning,
	}
}

func (m *Manager) hasInProgressRestore(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	restoreList := &openbaov1alpha1.OpenBaoRestoreList{}
	if err := m.client.List(ctx, restoreList, client.InNamespace(cluster.Namespace)); err != nil {
		// In some zero-trust deployments, the OpenBaoCluster controller may not have permissions
		// to list restore resources. Fallback to "no restore detected" in that case.
		if apierrors.IsForbidden(err) {
			logger.V(1).Info("Insufficient permissions to list OpenBaoRestore resources; cannot detect restore-in-progress", "error", err.Error())
			return false, nil
		}
		return false, fmt.Errorf("failed to list OpenBaoRestore resources: %w", err)
	}

	for i := range restoreList.Items {
		restore := &restoreList.Items[i]
		if restore.DeletionTimestamp != nil {
			continue
		}
		if restore.Spec.Cluster != cluster.Name {
			continue
		}
		if restore.Status.Phase == openbaov1alpha1.RestorePhaseCompleted ||
			restore.Status.Phase == openbaov1alpha1.RestorePhaseFailed ||
			restoreRecoveryReleased(restore) {
			continue
		}
		return true, nil
	}

	return false, nil
}

// A retained restore can keep an Unknown snapshot outcome after the restore
// controller releases the target. An acknowledgement alone does not release it.
func restoreRecoveryReleased(request *openbaov1alpha1.OpenBaoRestore) bool {
	status := &request.Status
	if status.Phase != openbaov1alpha1.RestorePhaseUnknown || status.CompletionTime.IsZero() {
		return false
	}
	switch status.AdministratorDisposition {
	case openbaov1alpha1.RestoreAdministratorResume, openbaov1alpha1.RestoreAdministratorAbandon:
		release := meta.FindStatusCondition(status.Conditions, constants.RestoreRecoveryReleasedConditionType)
		return release != nil && release.Status == metav1.ConditionTrue && release.ObservedGeneration == request.Generation
	default:
		return false
	}
}

// versionChangePending uses the same published voter evidence as AdminOps
// before allowing regular backups across a rolling version prefix change.
func (m *Manager) versionChangePending(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if cluster.Status.Upgrade == nil && (cluster.Status.CurrentVersion == cluster.Spec.Version || portworkload.VersionPrefixDiffers(cluster)) &&
		portworkload.ServingPoolKnown(cluster) {
		state, err := kube.ObservePrefixRollout(ctx, m.reader, cluster)
		return state != portworkload.PrefixUnchanged, err
	}
	return cluster.Spec.Version != cluster.Status.CurrentVersion, nil
}

// checkPreconditions verifies that backup can proceed.
func (m *Manager) checkPreconditions(ctx context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	// Check cluster is initialized.
	if !cluster.Status.Initialized {
		return newBackupSkipError("cluster is not initialized")
	}

	// Check cluster phase - don't backup during initialization.
	if cluster.Status.Phase == openbaov1alpha1.ClusterPhaseInitializing {
		return newBackupSkipError("cluster is initializing")
	}

	// The upgrade manager owns pre-upgrade snapshots. Hold regular backups
	// even before it records the first checkpoint or creates a snapshot Job.
	if cluster.Status.CurrentVersion != "" {
		pending, err := m.versionChangePending(ctx, cluster)
		if err != nil {
			return fmt.Errorf("observe voters before backup: %w", err)
		}
		if pending {
			if cluster.Spec.Upgrade != nil && cluster.Spec.Upgrade.PreUpgradeSnapshot {
				return newBackupSkipError("upgrade pending with pre-upgrade snapshot enabled")
			}
			return newBackupSkipError("upgrade pending")
		}
	}

	// Check if upgrade is in progress - skip scheduled backups during upgrades.
	// Exception: Pre-upgrade backups are triggered by the upgrade manager, not here.
	if cluster.Status.Upgrade != nil {
		return newBackupSkipError("upgrade in progress")
	}

	// Check if a pre-upgrade backup job exists or is in progress.
	// This is a fallback check in case the version check above didn't catch it
	// (e.g., if Status.CurrentVersion is empty or there's a timing issue).
	hasPreUpgradeJob, err := m.hasPreUpgradeBackupJob(ctx, cluster)
	if err != nil {
		return fmt.Errorf("failed to check for pre-upgrade backup job: %w", err)
	}
	if hasPreUpgradeJob {
		return newBackupSkipError("pre-upgrade backup in progress")
	}

	readiness, err := workloadidentity.EvaluateBackupReadiness(ctx, m.client, cluster)
	if err != nil {
		return fmt.Errorf("failed to evaluate backup Job prerequisites: %w", err)
	}
	if readiness.Status != metav1.ConditionTrue {
		return newBackupWarningError(readiness.Reason, readiness.Message)
	}

	return nil
}

func validateBackupHardenedConfiguration(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster == nil || cluster.Spec.Backup == nil {
		return nil
	}
	if cluster.Spec.Profile != openbaov1alpha1.ProfileHardened {
		return nil
	}
	if cluster.Spec.Network == nil || len(cluster.Spec.Network.EgressRules) == 0 {
		return operatorerrors.WithReason(
			constants.ReasonNetworkEgressRulesRequired,
			operatorerrors.WrapPermanentConfig(fmt.Errorf(
				"hardened profile with backups enabled requires explicit spec.network.egressRules so backup Jobs can reach the object storage endpoint",
			)),
		)
	}
	if !hardenedcontract.EgressRulesExplicit(cluster.Spec.Network.EgressRules) {
		return operatorerrors.WithReason(
			constants.ReasonSecurityViolation,
			operatorerrors.WrapPermanentConfig(fmt.Errorf(
				"hardened profile with backups enabled requires spec.network.egressRules entries to be port-scoped and target explicit non-wildcard peers",
			)),
		)
	}
	if violation := hardenedcontract.EvaluateStorageTarget("Backup", cluster.Spec.Backup.Target); violation != nil {
		return operatorerrors.WithReason(
			violation.Reason,
			operatorerrors.WrapPermanentConfig(fmt.Errorf("%s", violation.Message)),
		)
	}
	return nil
}
