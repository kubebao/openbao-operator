package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

func (r *lifecycleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.parent.run(ctx, req, controllerNameLifecycle, r.parent.liveReader(), r.reconcile)
}

func (r *lifecycleReconciler) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, recordError func(error)) (ctrl.Result, error) {
	if !cluster.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, logger, cluster)
	}
	if !controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
		return ctrl.Result{}, r.setFinalizer(ctx, cluster, true)
	}
	if cluster.Spec.Paused {
		return ctrl.Result{}, nil
	}
	// Keep timestamp writes outside the path from the live read to repair.
	defer func() {
		if err := r.parent.emitSecurityWarningEvents(ctx, logger, cluster); err != nil {
			logger.Error(err, "Failed to emit security warning events")
		}
	}()
	if cluster.Spec.Profile == "" {
		return ctrl.Result{}, nil
	}
	if result, blocked := r.parent.pauseForAdmissionDependencyLoss(ctx, logger, controllerNameLifecycle); blocked {
		return result, nil
	}
	return r.reconcileCluster(ctx, logger, cluster, recordError)
}

func (r *lifecycleReconciler) setFinalizer(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, present bool) error {
	before := cluster.DeepCopy()
	if present {
		controllerutil.AddFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer)
	} else {
		controllerutil.RemoveFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer)
	}
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.parent.Patch(ctx, cluster, patch); err != nil {
		return fmt.Errorf("update finalizer for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	return nil
}

func (r *lifecycleReconciler) finalize(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
		return ctrl.Result{}, nil
	}
	if r.parent.Applications == nil {
		return ctrl.Result{}, fmt.Errorf("OpenBaoCluster applications are not configured")
	}
	result, err := r.parent.Applications.HandleDeletion(ctx, logger, cluster)
	if err != nil || result.RequeueAfter > 0 {
		return ctrl.Result{RequeueAfter: result.RequeueAfter}, err
	}
	return ctrl.Result{}, r.setFinalizer(ctx, cluster, false)
}

func skipLifecycle(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster == nil ||
		!cluster.DeletionTimestamp.IsZero() ||
		cluster.Spec.Paused ||
		cluster.Spec.Profile == ""
}

// A replication wait must not starve repair. A slow repair must not
// prevent the operator from observing an outstanding Job. Each pass
// takes the earlier deadline and each mutation still checks its inputs.
func (r *lifecycleReconciler) reconcileCluster(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, recordError func(error)) (ctrl.Result, error) {
	if r.parent.Applications == nil {
		return ctrl.Result{}, fmt.Errorf("OpenBaoCluster applications are not configured")
	}
	observed := cluster.ObjectMeta
	pass := r.parent.Applications.StartPass()
	if cluster.Annotations[constants.AnnotationRestoreHold] != "" {
		// A restore owns the cluster. This pass changes nothing and only schedules the next one.
		return r.reconcileWorkload(ctx, logger, cluster, pass, recordError)
	}
	// Recover an existing installation before a newer desired template
	// can replace the observation used to establish its version.
	registered, err := r.parent.Applications.RegisterVersion(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if registered {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	workload, repairErr := r.reconcileWorkload(ctx, logger, cluster, pass, recordError)
	operations, opErr := r.reconcileOperations(ctx, logger, &observed, pass, recordError)
	if err := errors.Join(repairErr, opErr); err != nil {
		return ctrl.Result{}, err
	}
	if operations.RequeueAfter > 0 && (workload.RequeueAfter <= 0 || operations.RequeueAfter < workload.RequeueAfter) {
		return operations, nil
	}
	return workload, nil
}

// Recheck the request after infrastructure writes. A pause, deletion or
// replacement during repair belongs to a new pass through the lifecycle gates.
func (r *lifecycleReconciler) reconcileOperations(ctx context.Context, logger logr.Logger, cluster *metav1.ObjectMeta, pass *app.LifecyclePass, recordError func(error)) (ctrl.Result, error) {
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.parent.liveReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != cluster.UID || current.Generation != cluster.Generation ||
		skipLifecycle(current) || !controllerutil.ContainsFinalizer(current, openbaov1alpha1.OpenBaoClusterFinalizer) {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	pending, err := app.CheckReconciliation(current)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pending {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if result, err, blocked := r.parent.pauseForTenantOnboarding(ctx, logger, controllerNameLifecycle, current.Namespace); blocked {
		return result, err
	}
	if result, blocked := r.parent.pauseForAdmissionDependencyLoss(ctx, logger, controllerNameLifecycle); blocked {
		return result, nil
	}
	result, err := pass.ReconcileOperations(ctx, logger, current, recordError)
	return ctrl.Result{RequeueAfter: result.RequeueAfter}, err
}

func (r *lifecycleReconciler) reconcileWorkload(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pass *app.LifecyclePass,
	recordError func(error),
) (ctrl.Result, error) {
	original := cluster.DeepCopy()

	appResult, appErr := pass.ReconcileWorkload(
		ctx,
		logger,
		original,
		cluster,
		recordError,
	)
	if appErr == nil && cluster.Status.Workload != nil &&
		(cluster.Status.Workload.LastError == nil || cluster.Status.Initialized) {
		// Pods are not watched in either mode. Refresh an idle workload so later
		// terminal status or finalizer changes can complete a pending deletion.
		refresh := steadyStateStatusRefreshRequeueAfter(time.Now())
		if appResult.RequeueAfter <= 0 {
			appResult.RequeueAfter = refresh
		} else if !r.parent.SingleTenantMode && (cluster.Status.Initialized || portauth.PolicyReconciliationEnabled(cluster)) {
			// Multi-tenant infrastructure relies on polling rather than child watches.
			// The policy verification cache must not lengthen that repair interval.
			appResult.RequeueAfter = min(appResult.RequeueAfter, refresh)
		}
	}
	return ctrl.Result{RequeueAfter: appResult.RequeueAfter}, appErr
}
