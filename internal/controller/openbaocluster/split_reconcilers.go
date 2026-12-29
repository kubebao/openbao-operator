package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

type lifecycleReconciler struct {
	parent *OpenBaoClusterReconciler
}

type openBaoClusterStatusReconciler struct {
	parent *OpenBaoClusterReconciler
}

func reconcileErrorReason(err error) string {
	return appopenbaocluster.ReconcileErrorReason(err)
}

func (r *OpenBaoClusterReconciler) loggerFor(ctx context.Context, _ ctrl.Request, _ string) logr.Logger {
	// controller-runtime already injects controller/reconcile identifiers, including
	// namespace/name for the reconciled object.
	return log.FromContext(ctx)
}

func (r *lifecycleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	start := time.Now()
	reconcileMetrics := observability.NewReconcileMetrics(req.Namespace, req.Name, controllerNameLifecycle)
	recordedError := false
	recordError := func(e error) {
		if e == nil {
			return
		}
		reconcileMetrics.IncrementError(reconcileErrorReason(e))
		recordedError = true
	}
	defer func() {
		reconcileMetrics.ObserveDuration(time.Since(start).Seconds())
		if err != nil && !recordedError {
			recordError(err)
		}
	}()

	logger := r.parent.loggerFor(ctx, req, controllerNameLifecycle)
	logger.V(1).Info("Reconciling OpenBaoCluster lifecycle")

	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.parent.liveReader().Get(ctx, req.NamespacedName, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			reconcileMetrics.Clear()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("read cluster for lifecycle reconciliation: %w", err)
	}
	if skipLifecycle(cluster) {
		if !cluster.DeletionTimestamp.IsZero() &&
			!controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
			reconcileMetrics.Clear()
		}
		return ctrl.Result{}, nil
	}
	if result, err, blocked := r.parent.pauseForTenantOnboarding(ctx, logger, controllerNameLifecycle, cluster.Namespace); blocked {
		return result, err
	}

	if result, blocked := r.parent.pauseForAdmissionDependencyLoss(ctx, logger, controllerNameLifecycle); blocked {
		return result, nil
	}
	if !controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	return r.reconcileCluster(ctx, logger, cluster, recordError)
}

func skipLifecycle(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster == nil ||
		!cluster.DeletionTimestamp.IsZero() ||
		cluster.Spec.Paused ||
		cluster.Spec.Profile == ""
}

func (r *OpenBaoClusterReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// A replication wait must not starve repair. A slow repair must not
// prevent the operator from observing an outstanding Job. Each pass
// takes the earlier deadline and each mutation still checks its inputs.
func (r *lifecycleReconciler) reconcileCluster(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, recordError func(error)) (ctrl.Result, error) {
	if r.parent.Applications == nil {
		return ctrl.Result{}, fmt.Errorf("OpenBaoCluster applications are not configured")
	}
	observed := cluster.ObjectMeta
	held := r.parent.APIMigrationHold || cluster.Annotations[constants.AnnotationRestoreHold] != ""
	workload, repairErr := r.reconcileWorkload(ctx, logger, cluster, recordError)
	if held {
		return workload, repairErr
	}
	operations, opErr := r.reconcileOperations(ctx, logger, &observed, recordError)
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
func (r *lifecycleReconciler) reconcileOperations(ctx context.Context, logger logr.Logger, cluster *metav1.ObjectMeta, recordError func(error)) (ctrl.Result, error) {
	current := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.parent.liveReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != cluster.UID || current.Generation != cluster.Generation ||
		skipLifecycle(current) || !controllerutil.ContainsFinalizer(current, openbaov1alpha1.OpenBaoClusterFinalizer) {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	result, err := r.parent.Applications.ReconcileAdminOps(ctx, logger, current.DeepCopy(), current, recordError)
	return ctrl.Result{RequeueAfter: result.RequeueAfter}, err
}

func (r *lifecycleReconciler) reconcileWorkload(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	recordError func(error),
) (ctrl.Result, error) {
	original := cluster.DeepCopy()

	appResult, appErr := r.parent.Applications.ReconcileWorkload(
		ctx,
		logger,
		original,
		cluster,
		recordError,
	)
	if appErr == nil &&
		cluster.Status.Workload != nil &&
		cluster.Status.Workload.LastError == nil {
		// Pods are not watched in either mode. Refresh an idle workload so later
		// terminal status or finalizer changes can complete a pending deletion.
		refresh := steadyStateStatusRefreshRequeueAfter(time.Now())
		if appResult.RequeueAfter <= 0 {
			appResult.RequeueAfter = refresh
		} else if !r.parent.SingleTenantMode && portauth.PolicyReconciliationEnabled(cluster) {
			// Multi-tenant infrastructure relies on polling rather than child watches.
			// The policy verification cache must not lengthen that repair interval.
			appResult.RequeueAfter = min(appResult.RequeueAfter, refresh)
		}
	}
	return ctrl.Result{RequeueAfter: appResult.RequeueAfter}, appErr
}

func (r *openBaoClusterStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	start := time.Now()
	reconcileMetrics := observability.NewReconcileMetrics(req.Namespace, req.Name, controllerNameStatus)
	recordedError := false
	recordError := func(e error) {
		if e == nil {
			return
		}
		reconcileMetrics.IncrementError(reconcileErrorReason(e))
		recordedError = true
	}
	defer func() {
		reconcileMetrics.ObserveDuration(time.Since(start).Seconds())
		if err != nil && !recordedError {
			recordError(err)
		}
	}()

	logger := r.parent.loggerFor(ctx, req, controllerNameStatus)
	logger.V(1).Info("Reconciling OpenBaoCluster status")

	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := r.parent.Get(ctx, req.NamespacedName, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			reconcileMetrics.Clear()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get OpenBaoCluster %s/%s: %w", req.Namespace, req.Name, err)
	}

	if !cluster.DeletionTimestamp.IsZero() {
		logger.Info("OpenBaoCluster is marked for deletion")
		if controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
			if r.parent.Applications == nil {
				return ctrl.Result{}, fmt.Errorf("OpenBaoCluster applications are not configured")
			}
			deletionResult, err := r.parent.Applications.HandleDeletion(ctx, logger, cluster)
			if err != nil {
				return ctrl.Result{}, err
			}
			if deletionResult.RequeueAfter > 0 {
				return ctrl.Result{RequeueAfter: deletionResult.RequeueAfter}, nil
			}
			original := cluster.DeepCopy()
			controllerutil.RemoveFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer)
			if err := r.parent.Patch(ctx, cluster, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
			}
		}
		reconcileMetrics.Clear()
		return ctrl.Result{}, nil
	}

	if result, err, blocked := r.parent.pauseForTenantOnboarding(ctx, logger, controllerNameStatus, cluster.Namespace); blocked {
		return result, err
	}

	if !controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
		original := cluster.DeepCopy()
		controllerutil.AddFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer)
		if err := r.parent.Patch(ctx, cluster, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
		}
		return ctrl.Result{}, nil
	}

	if cluster.Spec.Paused {
		if err := r.parent.updateStatusForPaused(ctx, logger, cluster); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := r.parent.emitSecurityWarningEvents(ctx, logger, cluster); err != nil {
		logger.Error(err, "Failed to emit security warning events")
	}

	if cluster.Spec.Profile == "" {
		if err := r.parent.updateStatusForProfileNotSet(ctx, logger, cluster); err != nil {
			return ctrl.Result{}, err
		}
		requeueAfter := safetyNetRequeueAfter(time.Now())
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	statusUpdateResult, err := r.parent.updateStatus(ctx, logger, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if statusUpdateResult.RequeueAfter > 0 {
		return statusUpdateResult, nil
	}

	if r.parent.Applications != nil && r.parent.Applications.InitializationConfigured() && !cluster.Status.Initialized {
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}

	// In steady state, keep status fresh on a normal cadence. In multi-tenant mode
	// we do not watch child resources directly, so relying only on the safety-net
	// requeue can leave health conditions stale for many minutes after runtime drift.
	requeueAfter := steadyStateStatusRefreshRequeueAfter(time.Now())
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func steadyStateStatusRefreshRequeueAfter(now time.Time) time.Duration {
	if constants.RequeueStandard > 0 {
		return constants.RequeueStandard
	}
	return safetyNetRequeueAfter(now)
}

func safetyNetRequeueAfter(now time.Time) time.Duration {
	jitterNanos := now.UnixNano() % int64(constants.RequeueSafetyNetJitter)
	return constants.RequeueSafetyNetBase + time.Duration(jitterNanos)
}
