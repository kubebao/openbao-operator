package restore

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

// A prepared restore can outlive the controller that accepted it. Only a
// verified voter pool may receive a new restore Job or a managed restart.
func verifyRestoreHandoff(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := portworkload.RequireRollingUpdate(cluster); err != nil {
		return fmt.Errorf("verify restore target: %w", err)
	}
	if portworkload.HandoffPending(cluster) {
		return fmt.Errorf("wait for the controller to verify the RollingUpdate handoff before restoring")
	}
	return nil
}

// validateCluster validates that the target cluster exists and checks hardened profile requirements.
// Returns (cluster, result, error) where result is non-nil if validation failed and should return early.
func (m *Manager) validateCluster(ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore) (*openbaov1alpha1.OpenBaoCluster, *ctrl.Result, error) {
	// The CRD has the same rule. An earlier CRD could store a request without it.
	if source := restore.Spec.Source; source.ExpectedDigest == "" && !source.AllowUnverifiedSnapshot {
		result, err := m.failRestore(ctx, logger, restore,
			"spec.source.expectedDigest is required unless allowUnverifiedSnapshot is true, create a new OpenBaoRestore")
		return nil, &result, err
	}

	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := m.reader.Get(ctx, types.NamespacedName{
		Namespace: restore.Namespace,
		Name:      restore.Spec.Cluster,
	}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			result, err := m.failRestore(ctx, logger, restore, fmt.Sprintf("target cluster %q not found", restore.Spec.Cluster))
			return nil, &result, err
		}
		return nil, nil, fmt.Errorf("failed to get target cluster: %w", err)
	}

	if err := verifyRestoreHandoff(cluster); err != nil {
		return nil, nil, err
	}
	if cluster.Spec.Profile == openbaov1alpha1.ProfileHardened &&
		(cluster.Spec.Network == nil || len(cluster.Spec.Network.EgressRules) == 0) {
		result, err := m.failRestore(ctx, logger, restore,
			"Hardened profile requires explicit spec.network.egressRules so restore Jobs can reach the object storage endpoint")
		return nil, &result, err
	}
	if cluster.Spec.Profile == openbaov1alpha1.ProfileHardened {
		if cluster.Spec.Network != nil && !hardenedcontract.EgressRulesExplicit(cluster.Spec.Network.EgressRules) {
			result, err := m.failRestore(ctx, logger, restore,
				"Hardened profile requires spec.network.egressRules entries to be port-scoped and target explicit non-wildcard peers")
			return nil, &result, err
		}
		if violation := hardenedcontract.EvaluateStorageTarget("Restore", restore.Spec.Source.Target); violation != nil {
			result, err := m.failRestore(ctx, logger, restore, violation.Message)
			return nil, &result, err
		}
	}
	if restoreExecutorMode(restore, cluster) == constants.ExecutorModeRestoreAzureIdentity {
		if result, err := m.checkAzureReader(ctx, logger, restore, cluster); result != nil || err != nil {
			return nil, result, err
		}
	}

	return cluster, nil, nil
}

// acquireOperationLock acquires the cluster operation lock for the restore operation.
// Returns (lockBefore, forceAcquired, result, error) where result is non-nil if lock acquisition failed and should return early.
func (m *Manager) acquireOperationLock(ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OperationLockStatus, bool, *ctrl.Result, error) {
	lock := restoreOperationLock(restore)

	if restore.Spec.OverrideOperationLock && !restore.Spec.Force {
		result, err := m.failRestore(ctx, logger, restore, "overrideOperationLock requires force: true")
		return nil, false, &result, err
	}

	forceIf := func(current *openbaov1alpha1.OperationLockStatus) bool {
		return canOverrideRestoreLock(restore, current)
	}
	acquireResult, err := m.acquireRestoreLock(ctx, restore, cluster, forceIf)
	lockBefore := acquireResult.PreviousLock
	forceAcquired := acquireResult.Forced
	// A confirmed takeover cannot be reconstructed on renewal. Report it
	// even when a later request check stops this pass before the status write.
	if forceAcquired && lockBefore != nil {
		logging.LogAuditEvent(logger, logging.EventOperationLockForceAcquired, map[string]string{
			"cluster_namespace":  restore.Namespace,
			"cluster_name":       restore.Spec.Cluster,
			"restore_name":       restore.Name,
			"operation":          string(openbaov1alpha1.ClusterOperationRestore),
			"holder":             lock.Holder,
			"replaced_operation": string(lockBefore.Operation),
			"replaced_holder":    lockBefore.Holder,
		})
		m.emitWarningEvent(restore, ReasonOperationLockOverride,
			"OverrideOperationLock used; cleared existing lock operation=%s holder=%s", lockBefore.Operation, lockBefore.Holder)
	}
	if err != nil {
		if opslifecycle.IsLockHeld(err) {
			fields := map[string]string{
				"cluster_namespace": restore.Namespace,
				"cluster_name":      restore.Spec.Cluster,
				"restore_name":      restore.Name,
				"operation":         string(openbaov1alpha1.ClusterOperationRestore),
				"holder":            lock.Holder,
			}
			opslifecycle.AddHeldAuditFields(fields, err)
			logging.LogAuditEvent(logger, logging.EventOperationLockBlocked, fields)
			m.emitWarningEvent(restore, ReasonOperationLockBlocked, "Restore is waiting for the cluster operation lock: %v", err)
			original := restore.DeepCopy()
			restore.Status.Message = restoreWaitingForOperationLockStatusMessage(err)
			if statusErr := m.patchStatus(ctx, restore, original); statusErr != nil {
				return nil, false, nil, fmt.Errorf("failed to patch restore status after lock contention: %w", statusErr)
			}
			result := ctrl.Result{RequeueAfter: opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention)}
			return nil, false, &result, nil
		}
		return nil, false, nil, fmt.Errorf("failed to acquire cluster operation lock: %w", err)
	}
	if !forceAcquired && !lock.IsHeldBy(lockBefore) {
		logging.LogAuditEvent(logger, logging.EventOperationLockAcquired, map[string]string{
			"cluster_namespace": restore.Namespace,
			"cluster_name":      restore.Spec.Cluster,
			"restore_name":      restore.Name,
			"operation":         string(openbaov1alpha1.ClusterOperationRestore),
			"holder":            lock.Holder,
		})
	}

	return lockBefore, forceAcquired, nil, nil
}

func setLockOverrideCondition(restore *openbaov1alpha1.OpenBaoRestore, lockBefore *openbaov1alpha1.OperationLockStatus) {
	meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
		Type:               constants.ConditionTypeOperationLockOverride,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: restore.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             constants.ReasonOperationLockOverridden,
		Message:            fmt.Sprintf("Cleared existing lock operation=%s holder=%s", lockBefore.Operation, lockBefore.Holder),
	})
}

// validateClusterState validates that the cluster is in a valid state for restore.
// Returns (result, error) where result is non-nil if validation failed and should return early.
func (m *Manager) validateClusterState(ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster) (*ctrl.Result, error) {
	if !restore.Spec.Force {
		if !cluster.Status.Initialized {
			result, err := m.failRestore(ctx, logger, restore, "target cluster is not initialized (use force: true to override)")
			return &result, err
		}

		upgradingCond := meta.FindStatusCondition(cluster.Status.Conditions, string(openbaov1alpha1.ConditionUpgrading))
		if upgradingCond != nil && upgradingCond.Status == metav1.ConditionTrue {
			result, err := m.failRestore(ctx, logger, restore, "cannot restore while cluster is upgrading")
			return &result, err
		}
	}

	return nil, nil
}

// validateExecutionReadiness validates restore auth, storage, and hardened-profile
// egress prerequisites the operator can verify before creating a restore Job.
func (m *Manager) validateExecutionReadiness(ctx context.Context, logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, *ctrl.Result, error) {
	readiness, err := workloadidentity.EvaluateRestoreReadiness(ctx, m.reader, restore, cluster)
	if err != nil {
		return "", nil, fmt.Errorf("failed to evaluate restore prerequisites: %w", err)
	}

	// A failed check can end the request. The profile can change and then
	// change back while we read a Secret. Retry if the target spec changed.
	if readiness.Status != metav1.ConditionTrue {
		live, err := m.readLockedTarget(ctx, restore, cluster)
		if err != nil {
			return "", nil, err
		}
		if live.Generation != cluster.Generation {
			return "", nil, fmt.Errorf("restore target generation changed during readiness checks")
		}
	}
	if err := m.patchRestoreConfigurationCondition(ctx, restore, readiness.Status, readiness.Reason, readiness.Message); err != nil {
		return "", nil, err
	}

	if readiness.Reason == constants.ReasonCredentialsSecretInvalid &&
		restoreExecutorMode(restore, cluster) == constants.ExecutorModeRestoreAzureIdentity {
		result, err := m.handleAzureReaderFailure(ctx, logger, restore, cluster, readiness)
		return "", result, err
	}
	if readiness.Status != metav1.ConditionTrue {
		result, err := m.failRestore(ctx, logger, restore, readiness.Message)
		return "", &result, err
	}

	return readiness.AzureIdentity, nil, nil
}

// validatePreparedRestore checks the prerequisites again immediately before the target hold.
func (m *Manager) validatePreparedRestore(ctx context.Context, logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster,
) (string, *ctrl.Result, error) {
	// Use the same Secret read for the readiness condition and the Job we
	// are about to commit. A retry can select a different method.
	identity, result, err := m.validateExecutionReadiness(ctx, logger, restore, cluster)
	if result != nil || err != nil {
		return "", result, err
	}
	if restore.Spec.ClusterTemplate == nil {
		pool, err := m.mismatchedRestorePool(ctx, cluster)
		if err != nil {
			return "", nil, err
		}
		if pool != nil {
			result, err := m.failRestore(ctx, logger, restore, fmt.Sprintf(
				"Target pool %s is not ready for restore. Check StatefulSet ownership and the requested count "+
					"(%d replicas), then create a new OpenBaoRestore.",
				pool.name, pool.replicas))
			return "", &result, err
		}
	}
	result, err = m.validateRestoreSourceAndDeadline(ctx, logger, restore)
	return identity, result, err
}

func (m *Manager) validateRestoreSourceAndDeadline(ctx context.Context, logger logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
) (*ctrl.Result, error) {
	if result, err := m.validateAzureTestSource(ctx, logger, restore); result != nil || err != nil {
		return result, err
	}
	// Verification and the target hold can consume the remaining preparation time.
	if !time.Now().Before(restorePreparationDeadline(restore.Status.Execution)) {
		result, err := m.failRestore(ctx, logger, restore, restorePreparationExpiredMessage)
		return &result, err
	}
	return nil, nil
}

// The hold stops the workload controller. Reject a pending replica change
// before commitment so the controller can finish it and Resume can use the
// requested topology. A failed read leaves the prepared request retryable.
func (m *Manager) mismatchedRestorePool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*restorePool, error) {
	for _, pool := range restorePools(cluster) {
		sts := &appsv1.StatefulSet{}
		err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: pool.name}, sts)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read restore target pool %s: %w", pool.name, err)
		}
		// Disabled readers can still have an owned StatefulSet while they drain.
		if pool.replicas == 0 && (apierrors.IsNotFound(err) || !metav1.IsControlledBy(sts, cluster)) {
			continue
		}
		if err != nil || !pool.matches(cluster, sts) {
			return &pool, nil
		}
	}
	return nil, nil
}

// ensureRestoreResources ensures the ServiceAccount and RBAC resources exist for the restore operation.
func (m *Manager) ensureRestoreResources(ctx context.Context, logger logr.Logger, restore *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := m.ensureRestoreServiceAccount(ctx, logger, restore, cluster); err != nil {
		return fmt.Errorf("failed to ensure restore service account: %w", err)
	}

	if err := m.ensureRestoreRBAC(ctx, logger, restore, cluster); err != nil {
		return fmt.Errorf("failed to ensure restore RBAC: %w", err)
	}

	return nil
}

// ensureRestoreServiceAccount validates an existing reader account or applies
// the generated restore account.
func (m *Manager) ensureRestoreServiceAccount(
	ctx context.Context,
	_ logr.Logger,
	restore *openbaov1alpha1.OpenBaoRestore,
	cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	if restore.Spec.ServiceAccountName != "" {
		sa := &corev1.ServiceAccount{}
		if err := m.reader.Get(ctx, client.ObjectKey{Namespace: restore.Namespace, Name: restore.Spec.ServiceAccountName}, sa); err != nil {
			return fmt.Errorf("read existing restore ServiceAccount: %w", err)
		}
		if sa.DeletionTimestamp != nil {
			return fmt.Errorf("restore ServiceAccount %s/%s is deleting", sa.Namespace, sa.Name)
		}
		for key, value := range workloadidentity.ServiceAccountAnnotations(restore.Spec.Source.Target) {
			if sa.Annotations[key] != value {
				return fmt.Errorf("restore ServiceAccount %s/%s does not have the requested workload identity annotation %s", sa.Namespace, sa.Name, key)
			}
		}
		return nil
	}
	return EnsureRestoreServiceAccount(ctx, m.client, m.scheme, cluster, restore.Spec.Source.Target)
}

// ensureRestoreRBAC creates RBAC for the restore service account using Server-Side Apply.
// The restore job needs permission to list pods for leader discovery.
func (m *Manager) ensureRestoreRBAC(ctx context.Context, _ logr.Logger, request *openbaov1alpha1.OpenBaoRestore, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return ensureRestoreRBACForServiceAccount(ctx, m.client, m.scheme, cluster,
		resourceidentity.RestoreServiceAccountName(cluster, request), request.Name)
}
