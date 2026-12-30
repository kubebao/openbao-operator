package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

// UpgradeOperationLockHolder is the shared holder identity for upgrade-owned
// operation locks.
const UpgradeOperationLockHolder = constants.UpgradeLockHolder

var upgradeOperationLock = opslifecycle.OperationLock{
	Holder:    UpgradeOperationLockHolder,
	Operation: openbaov1alpha1.ClusterOperationUpgrade,
}

// LockAcquireResult captures whether acquisition was blocked by another
// operation while preserving the original held-lock error for caller-specific
// handling.
type LockAcquireResult struct {
	Blocked bool
	LockErr error
}

// IsOperationLockHeld reports whether the error indicates another operation is
// holding the cluster operation lock.
func IsOperationLockHeld(err error) bool {
	return opslifecycle.IsLockHeld(err)
}

// IsUpgradeOperationLockHeldByUs reports whether the current operation lock is
// owned by the upgrade flow.
func IsUpgradeOperationLockHeldByUs(lock *openbaov1alpha1.OperationLockStatus) bool {
	return upgradeOperationLock.IsHeldBy(lock)
}

// AcquireUpgradeLockWithReader acquires the upgrade lock and emits the common
// audit event shape for success and lock contention using a dedicated reader.
func AcquireUpgradeLockWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	message string,
) (LockAcquireResult, error) {
	return AcquireUpgradeLockWithReaderIf(ctx, reader, c, logger, cluster, message, nil)
}

// AcquireUpgradeLockWithReaderIf rechecks the caller's checkpoint before
// each optimistic acquisition and keeps the normal upgrade audit events.
func AcquireUpgradeLockWithReaderIf(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	message string,
	check func(*openbaov1alpha1.OpenBaoCluster) error,
) (LockAcquireResult, error) {
	result := LockAcquireResult{}
	lockHeldByUs := false
	if cluster != nil {
		lockHeldByUs = IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock)
	}

	opts := opslifecycle.AcquireOptions{Message: message, Check: check}
	if err := opslifecycle.AcquireWithReader(ctx, reader, c, cluster, upgradeOperationLock, opts); err != nil {
		if !IsOperationLockHeld(err) {
			return result, err
		}

		result.Blocked = true
		result.LockErr = err

		fields := upgradeLockAuditFields(cluster)
		opslifecycle.AddHeldAuditFields(fields, err)
		logging.LogAuditEvent(logger, logging.EventOperationLockBlocked, fields)

		return result, nil
	}

	if !lockHeldByUs {
		logging.LogAuditEvent(logger, logging.EventOperationLockAcquired, upgradeLockAuditFields(cluster))
	}

	return result, nil
}

// ReleaseUpgradeLockIfHeldWithReader releases the upgrade lock when it is currently owned
// by the upgrade flow using a dedicated reader for fresh read-before-write visibility.
func ReleaseUpgradeLockIfHeldWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	return ReleaseUpgradeLockIfHeldWithReaderIf(ctx, reader, c, logger, cluster, nil)
}

// ReleaseUpgradeLockIfHeldWithReaderIf checks the reservation and the caller's
// checkpoint on every attempt, including retries after a status conflict.
func ReleaseUpgradeLockIfHeldWithReaderIf(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	check func(*openbaov1alpha1.OpenBaoCluster) error,
) error {
	if cluster == nil {
		return fmt.Errorf("cluster is required")
	}
	if !IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		return nil
	}

	verify := func(live *openbaov1alpha1.OpenBaoCluster) error {
		if !cluster.Status.OperationLock.SameReservation(live.Status.OperationLock) {
			return fmt.Errorf("upgrade reservation changed before lock release")
		}
		if !equality.Semantic.DeepEqual(live.Status.Upgrade, cluster.Status.Upgrade) ||
			!equality.Semantic.DeepEqual(live.Status.RollingPreparation(), cluster.Status.RollingPreparation()) {
			return fmt.Errorf("rolling upgrade progress changed before lock release")
		}
		if check != nil {
			return check(live)
		}
		return nil
	}
	if err := opslifecycle.ReleaseWithReaderIf(ctx, reader, c, cluster, upgradeOperationLock, verify); err != nil {
		if IsOperationLockHeld(err) {
			logger.V(1).Info("Upgrade operation lock changed ownership before release")
			return nil
		}
		return fmt.Errorf("failed to release upgrade operation lock: %w", err)
	}

	logging.LogAuditEvent(logger, logging.EventOperationLockReleased, upgradeLockAuditFields(cluster))
	return nil
}

// ReleaseUpgradeLockOnErrorIfHeldWithReader joins the original cause with any
// upgrade lock release error when the caller indicates the upgrade never
// reached its active state, using a dedicated reader for fresh visibility.
func ReleaseUpgradeLockOnErrorIfHeldWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	shouldRelease bool,
	cause error,
	releaseErrorMessage string,
) error {
	if cause == nil || cluster == nil || !shouldRelease {
		return cause
	}

	if err := ReleaseUpgradeLockIfHeldWithReader(ctx, reader, c, logger, cluster); err != nil {
		if releaseErrorMessage == "" {
			return errors.Join(cause, err)
		}
		return errors.Join(cause, fmt.Errorf("%s: %w", releaseErrorMessage, err))
	}

	return cause
}

func upgradeLockAuditFields(cluster *openbaov1alpha1.OpenBaoCluster) map[string]string {
	if cluster == nil {
		return map[string]string{
			"operation": string(openbaov1alpha1.ClusterOperationUpgrade),
			"holder":    UpgradeOperationLockHolder,
		}
	}

	return map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"operation":         string(openbaov1alpha1.ClusterOperationUpgrade),
		"holder":            UpgradeOperationLockHolder,
	}
}
