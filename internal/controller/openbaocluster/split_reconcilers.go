package openbaocluster

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
)

// ControllerRuntime groups the controller-runtime and operator process
// dependencies shared by lifecycle and status reconciliation.
type ControllerRuntime struct {
	APIReader        client.Reader
	AdmissionTracker *admission.Tracker
	Recorder         events.EventRecorder
	// SingleTenantMode indicates the controller is running in single-tenant mode.
	// When true, the controller uses Owns() watches for event-driven reconciliation
	// and caching is enabled for the watched namespace.
	SingleTenantMode bool
	// APIMigrationHold suppresses administrative operations before application
	// delegation. It requires an external admission freeze and a healthy, stable
	// installation; workload reconciliation and deletion are not held.
	APIMigrationHold bool
}

// OpenBaoClusterReconciler reconciles an OpenBaoCluster object.
type OpenBaoClusterReconciler struct {
	client.Client
	ControllerRuntime
	Applications *appopenbaocluster.Applications
}

type lifecycleReconciler struct {
	parent *OpenBaoClusterReconciler
}

type healthReconciler struct {
	parent *OpenBaoClusterReconciler
}

type clusterHandler func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, func(error)) (ctrl.Result, error)

// Run the shared read, metrics and tenant checks. A deleting cluster must
// always reach its finalizer, even after tenant provisioning has stopped.
func (r *OpenBaoClusterReconciler) run(ctx context.Context, req ctrl.Request, controller string, reader client.Reader, handle clusterHandler) (result ctrl.Result, err error) {
	start := time.Now()
	metrics := observability.NewReconcileMetrics(req.Namespace, req.Name, controller)
	recorded := false
	recordError := func(e error) {
		if e != nil {
			metrics.IncrementError(appopenbaocluster.ReconcileErrorReason(e))
			recorded = true
		}
	}
	defer func() {
		metrics.ObserveDuration(time.Since(start).Seconds())
		if !recorded {
			recordError(err)
		}
	}()
	logger := log.FromContext(ctx)
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	if err := reader.Get(ctx, req.NamespacedName, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.Clear()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("read OpenBaoCluster %s: %w", req.NamespacedName, err)
	}
	pending, err := appopenbaocluster.CheckReconciliation(cluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("OpenBaoCluster %s needs a compatible operator: %w", req.NamespacedName, err)
	}
	if cluster.DeletionTimestamp.IsZero() {
		if result, err, blocked := r.pauseForTenantOnboarding(ctx, logger, controller, cluster.Namespace); blocked {
			return result, err
		}
	}
	// Only the lifecycle reconciler can accept a previous operator's switch.
	// Leave its readiness evidence untouched until the live handoff succeeds.
	if pending {
		if controller == controllerNameHealth {
			return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
		}
		if r.Applications == nil || r.APIMigrationHold {
			return ctrl.Result{}, fmt.Errorf("cannot verify the previous operator's RollingUpdate handoff for %s", req.NamespacedName)
		}
		changed, registerErr := r.Applications.RegisterVersion(ctx, cluster)
		if registerErr != nil {
			return ctrl.Result{}, fmt.Errorf("verify RollingUpdate handoff for %s: %w", req.NamespacedName, registerErr)
		}
		if !changed {
			return ctrl.Result{}, fmt.Errorf("finish the RollingUpdate switch on the previous operator for %s", req.NamespacedName)
		}
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	result, err = handle(ctx, logger, cluster, recordError)
	if err == nil && !cluster.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(cluster, openbaov1alpha1.OpenBaoClusterFinalizer) {
		metrics.Clear()
	}
	return result, err
}

func (r *OpenBaoClusterReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}
