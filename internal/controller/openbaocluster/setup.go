package openbaocluster

import (
	"fmt"
	"time"

	"golang.org/x/time/rate"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorpredicates "github.com/kubebao/openbao-operator/internal/platform/predicates"
)

// SetupWithManager serializes installation changes for each cluster.
// Observations stay on a separate queue so a slow operation does not
// prevent the operator from reporting cluster health.
func (r *OpenBaoClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Applications == nil {
		return fmt.Errorf("OpenBaoCluster applications are not configured")
	}
	lifecycle := ctrl.NewControllerManagedBy(mgr).For(&openbaov1alpha1.OpenBaoCluster{})
	// Multi-tenant installations use direct reads and timed refreshes.
	// Only the single-tenant role can watch namespaced children.
	if r.SingleTenantMode {
		lifecycle = lifecycle.Owns(&appsv1.StatefulSet{}).Owns(&corev1.Service{}).Owns(&corev1.ConfigMap{}).
			Owns(&corev1.Secret{}).Owns(&batchv1.Job{}).Owns(&corev1.ServiceAccount{})
	}
	if err := lifecycle.WithEventFilter(lifecyclePredicate()).WithOptions(controller.Options{MaxConcurrentReconciles: 2, RateLimiter: newControllerRateLimiter()}).
		Named(controllerNameLifecycle).Complete(&lifecycleReconciler{parent: r}); err != nil {
		return err
	}
	return healthController(mgr).Complete(&healthReconciler{parent: r})
}

func healthController(mgr ctrl.Manager) *ctrl.Builder {
	return ctrl.NewControllerManagedBy(mgr).For(&openbaov1alpha1.OpenBaoCluster{}).
		WithEventFilter(healthPredicate()).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, RateLimiter: newControllerRateLimiter()}).
		Named(controllerNameHealth)
}

func newControllerRateLimiter() workqueue.TypedRateLimiter[ctrl.Request] {
	return workqueue.NewTypedMaxOfRateLimiter(
		workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](1*time.Second, 60*time.Second),
		&workqueue.TypedBucketRateLimiter[ctrl.Request]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
	)
}

func lifecyclePredicate() predicate.Predicate {
	return operatorpredicates.OpenBaoClusterPredicateWithOptions(operatorpredicates.OpenBaoClusterPredicateOptions{
		ReconcileOnAcceptedUpgradeStrategy: true,
		ReconcileOnServingVoters:           true,
		ReconcileOnOperationLock:           true,
		ReconcileOnUpgradeStatus:           true,
		ReconcileOnBackupStatus:            true,
		ReconcileOnBreakGlass:              true,
	})
}

func healthPredicate() predicate.Predicate {
	return operatorpredicates.OpenBaoClusterPredicateWithOptions(operatorpredicates.OpenBaoClusterPredicateOptions{
		ReconcileOnUpgradeStatus:      true,
		ReconcileOnUpgradePreparation: true,
		ReconcileOnBackupStatus:       true,
		ReconcileOnServingVoters:      true,
		ReconcileOnBreakGlass:         true,
		ReconcileOnWorkloadError:      true,
		ReconcileOnAdminOpsError:      true,
	})
}
