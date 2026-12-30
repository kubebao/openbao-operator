package backup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

// A stale decision must also stop follow-up work such as restore tests.
var errBackupObservationStale = errors.New("backup needs a fresh observation")

// Reconcile ensures backup configuration and status are aligned with the desired state for the given OpenBaoCluster.
// It checks if a backup is due, executes it if needed, and applies retention policies.
func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	logger = logger.WithValues("component", constants.ComponentBackup)
	_, triggerErr := m.rejectOversizedManualTrigger(ctx, logger, cluster)
	result, err := m.reconcileBackup(ctx, logger, cluster)
	if errors.Is(err, errBackupObservationStale) {
		if result.RequeueAfter == 0 {
			result.RequeueAfter = constants.RequeueShort
		}
		return result, triggerErr
	}
	// An invalid receipt or an unavailable retention writer must not delay
	// an existing restore test. Its child has independent identity and access.
	if restoreTestActive(cluster) && (errors.Is(err, errBackupReceipt) || errors.Is(err, errAzureRetentionCredentialRead)) {
		err = errors.Join(err, m.reconcileRestoreTest(ctx, logger, cluster, time.Now().UTC()))
	}
	return result, errors.Join(err, triggerErr)
}

func restoreTestActive(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Status.Backup != nil && cluster.Status.Backup.RestoreTest != nil &&
		cluster.Status.Backup.RestoreTest.Active != nil
}

func (m *Manager) reconcileBackup(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	metrics := NewMetrics(cluster.Namespace, cluster.Name)
	now := time.Now().UTC()

	if retentionActive(cluster) {
		m.syncBackupSizeForRetention(ctx, logger, cluster, metrics)
		result, err := m.reconcileRetention(ctx, logger, cluster, now)
		if err != nil {
			return result, err
		}
		if err := m.reconcileRestoreTest(ctx, logger, cluster, now); err != nil {
			return result, err
		}
		return result, nil
	}

	if backupOperationLock.IsHeldBy(cluster.Status.OperationLock) {
		if err := m.ensureBackupStatus(ctx, cluster); err != nil {
			return recon.Result{}, err
		}
		m.syncBackupStatusMetrics(cluster, metrics)
	} else if cluster.Spec.Backup != nil {
		if err := validateBackupHardenedConfiguration(cluster); err != nil {
			return recon.Result{}, err
		}
		if err := m.syncBackupMetrics(ctx, cluster, metrics); err != nil {
			return recon.Result{}, err
		}
		if err := EnsureBackupServiceAccount(ctx, m.client, m.scheme, cluster); err != nil {
			return recon.Result{}, fmt.Errorf("failed to ensure backup ServiceAccount: %w", err)
		}
		if err := EnsureBackupRBAC(ctx, m.client, m.scheme, cluster); err != nil {
			return recon.Result{}, fmt.Errorf("failed to ensure backup RBAC: %w", err)
		}
		if err := m.ensureBackupStatus(ctx, cluster); err != nil {
			return recon.Result{}, err
		}
	}

	observation, err := m.observeBackup(ctx, logger, cluster, now)
	if err != nil {
		if restoreTestActive(cluster) {
			err = errors.Join(err, m.reconcileRestoreTest(ctx, logger, cluster, now))
		}
		return recon.Result{}, err
	}
	decision := decideBackup(observation)
	result, err := m.applyBackupDecision(ctx, logger, cluster, metrics, decision)
	// A snapshot can commit before retention fails. Only publish the
	// duration read back from status, even on this partial success.
	if decision.kind == backupDecisionFinalize && cluster.Status.Backup != nil {
		metrics.syncLastDuration(cluster.Status.Backup.LastBackupDuration)
	}
	if err != nil {
		return result, err
	}
	if err := m.reconcileRestoreTest(ctx, logger, cluster, now); err != nil {
		return result, err
	}
	restoreTestEnabled := cluster.Spec.Backup != nil && cluster.Spec.Backup.RestoreTest != nil
	if (restoreTestEnabled || restoreTestActive(cluster)) && (result.RequeueAfter == 0 || result.RequeueAfter > restoreTestPoll) {
		result.RequeueAfter = restoreTestPoll
	}
	return result, nil
}

func (m *Manager) ensureBackupStatus(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Status.Backup != nil {
		return nil
	}

	if _, err := m.patchBackupProgress(ctx, cluster, &openbaov1alpha1.BackupStatus{}); err != nil {
		return fmt.Errorf("failed to initialize backup status: %w", err)
	}
	return nil
}

func (m *Manager) releaseBackupLock(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, contextNote string) error {
	reservation := heldBackupReservation(cluster)
	if err := opslifecycle.ReleaseWithReaderIf(ctx, m.reader, m.client, cluster, backupOperationLock, reservation.check); err != nil && !opslifecycle.IsLockHeld(err) {
		logger.Error(err, "Failed to release backup operation lock", "context", contextNote)
		return fmt.Errorf("failed to release backup operation lock %s: %w", contextNote, err)
	} else if err == nil {
		logging.LogAuditEvent(logger, logging.EventOperationLockReleased, map[string]string{
			"cluster_namespace": cluster.Namespace,
			"cluster_name":      cluster.Name,
			"operation":         string(openbaov1alpha1.ClusterOperationBackup),
			"holder":            backupOperationLockHolder,
		})
	}
	return nil
}
