/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// OpenBaoClusterPredicateOptions controls which OpenBaoCluster changes should trigger reconciliation.
type OpenBaoClusterPredicateOptions struct {
	// ReconcileOnAcceptedUpgradeStrategy enables reconciliation when the
	// operator-accepted upgrade strategy changes.
	ReconcileOnAcceptedUpgradeStrategy bool
	// ReconcileOnUpgradeStatus enables reconciliation when status.upgrade changes.
	ReconcileOnUpgradeStatus bool
	// ReconcileOnActiveUpgrade wakes Health for preparation and cancellation
	// before a rolling checkpoint exists. Ignore changes to upgrade history.
	ReconcileOnActiveUpgrade bool
	// ReconcileOnBackupStatus enables reconciliation when status.backup changes.
	ReconcileOnBackupStatus bool
	// ReconcileOnServingVoters enables reconciliation when the serving voter identity changes.
	ReconcileOnServingVoters bool
	// ReconcileOnBreakGlass enables reconciliation when status.breakGlass changes.
	ReconcileOnBreakGlass bool
	// ReconcileOnWorkloadError enables reconciliation when status.workload.lastError changes.
	ReconcileOnWorkloadError bool
	// ReconcileOnAdminOpsError enables reconciliation when status.adminOps.lastError changes.
	ReconcileOnAdminOpsError bool
	// ReconcileOnOperationLock wakes Lifecycle when an external holder takes
	// or releases a reservation. Ignore writes by Lifecycle itself.
	ReconcileOnOperationLock bool
}

// OpenBaoClusterPredicateWithOptions is like OpenBaoClusterPredicate but allows opting into
// reconciliation on specific status-based signals.
func OpenBaoClusterPredicateWithOptions(opts OpenBaoClusterPredicateOptions) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			// Always reconcile on create
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// Always reconcile on delete
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCluster, ok := e.ObjectOld.(*openbaov1alpha1.OpenBaoCluster)
			if !ok {
				return true // If type assertion fails, allow reconciliation to be safe
			}
			newCluster, ok := e.ObjectNew.(*openbaov1alpha1.OpenBaoCluster)
			if !ok {
				return true // If type assertion fails, allow reconciliation to be safe
			}
			return shouldReconcileOpenBaoClusterUpdate(opts, oldCluster, newCluster)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			// Always reconcile on generic events (rare, but be safe)
			return true
		},
	}
}

func shouldReconcileOpenBaoClusterUpdate(
	opts OpenBaoClusterPredicateOptions,
	oldCluster, newCluster *openbaov1alpha1.OpenBaoCluster,
) bool {
	if opts.ReconcileOnAcceptedUpgradeStrategy &&
		oldCluster.Status.AcceptedUpgradeStrategy != newCluster.Status.AcceptedUpgradeStrategy {
		return true
	}
	if opts.ReconcileOnUpgradeStatus && !equality.Semantic.DeepEqual(oldCluster.Status.Upgrade, newCluster.Status.Upgrade) {
		return true
	}
	if opts.ReconcileOnActiveUpgrade &&
		!equality.Semantic.DeepEqual(oldCluster.Status.ActiveUpgrade(), newCluster.Status.ActiveUpgrade()) {
		return true
	}
	if opts.ReconcileOnBackupStatus && !equality.Semantic.DeepEqual(oldCluster.Status.Backup, newCluster.Status.Backup) {
		return true
	}

	if opts.ReconcileOnServingVoters && !equality.Semantic.DeepEqual(oldCluster.Status.ServingVoters(), newCluster.Status.ServingVoters()) {
		return true
	}
	if opts.ReconcileOnBreakGlass && !equality.Semantic.DeepEqual(oldCluster.Status.BreakGlass, newCluster.Status.BreakGlass) {
		return true
	}
	if opts.ReconcileOnWorkloadError && !equality.Semantic.DeepEqual(workloadLastError(oldCluster), workloadLastError(newCluster)) {
		return true
	}
	if opts.ReconcileOnAdminOpsError && !equality.Semantic.DeepEqual(adminOpsLastError(oldCluster), adminOpsLastError(newCluster)) {
		return true
	}
	if opts.ReconcileOnOperationLock && reservationChanged(oldCluster.Status.OperationLock, newCluster.Status.OperationLock) {
		return true
	}

	// Reconcile if Generation changed (indicates Spec change)
	if oldCluster.Generation != newCluster.Generation {
		return true
	}

	// Reconcile if DeletionTimestamp changed
	if !oldCluster.DeletionTimestamp.Equal(newCluster.DeletionTimestamp) {
		return true
	}

	// Reconcile if finalizers changed
	if !equality.Semantic.DeepEqual(oldCluster.Finalizers, newCluster.Finalizers) {
		return true
	}

	// Reconcile if labels changed (may affect resource selection or behavior)
	if !equality.Semantic.DeepEqual(oldCluster.Labels, newCluster.Labels) {
		return true
	}

	// Reconcile if annotations changed (may affect behavior)
	if !equality.Semantic.DeepEqual(oldCluster.Annotations, newCluster.Annotations) {
		return true
	}

	// Filter out status-only updates
	return false
}

func workloadLastError(cluster *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.ControllerErrorStatus {
	if cluster.Status.Workload == nil {
		return nil
	}
	return cluster.Status.Workload.LastError
}

func adminOpsLastError(cluster *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.ControllerErrorStatus {
	if cluster.Status.AdminOps == nil {
		return nil
	}
	return cluster.Status.AdminOps.LastError
}

// OpenBaoTenantPredicate filters OpenBaoTenant events to only reconcile on
// meaningful changes. Similar to OpenBaoClusterPredicate, this filters out
// status-only updates.
func OpenBaoTenantPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			// Always reconcile on create
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// Always reconcile on delete
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldTenant, ok := e.ObjectOld.(*openbaov1alpha1.OpenBaoTenant)
			if !ok {
				return true // If type assertion fails, allow reconciliation to be safe
			}
			newTenant, ok := e.ObjectNew.(*openbaov1alpha1.OpenBaoTenant)
			if !ok {
				return true // If type assertion fails, allow reconciliation to be safe
			}

			// Reconcile if Generation changed (indicates Spec change)
			if oldTenant.Generation != newTenant.Generation {
				return true
			}

			// Reconcile if DeletionTimestamp changed
			if !oldTenant.DeletionTimestamp.Equal(newTenant.DeletionTimestamp) {
				return true
			}

			// Reconcile if finalizers changed
			if !equality.Semantic.DeepEqual(oldTenant.Finalizers, newTenant.Finalizers) {
				return true
			}

			// Reconcile if labels changed
			if !equality.Semantic.DeepEqual(oldTenant.Labels, newTenant.Labels) {
				return true
			}

			// Reconcile if annotations changed
			if !equality.Semantic.DeepEqual(oldTenant.Annotations, newTenant.Annotations) {
				return true
			}

			// Filter out status-only updates
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			// Always reconcile on generic events (rare, but be safe)
			return true
		},
	}
}

func reservationChanged(previous, next *openbaov1alpha1.OperationLockStatus) bool {
	return !previous.SameReservation(next) && (externalReservation(previous) || externalReservation(next))
}

func externalReservation(lock *openbaov1alpha1.OperationLockStatus) bool {
	if lock == nil {
		return false
	}
	switch lock.Operation {
	case openbaov1alpha1.ClusterOperationUpgrade:
		return lock.Holder != constants.UpgradeLockHolder
	case openbaov1alpha1.ClusterOperationBackup:
		return lock.Holder != constants.BackupLockHolder
	case openbaov1alpha1.ClusterOperationRestore:
		return true
	}
	return true
}
