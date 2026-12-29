package openbaocluster

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func (r *healthReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.parent.run(ctx, req, controllerNameHealth, r.parent.Client, r.reconcile)
}

func (r *healthReconciler) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, _ func(error)) (ctrl.Result, error) {
	if !cluster.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if cluster.Spec.Paused {
		return ctrl.Result{}, r.parent.updateStatusForPaused(ctx, logger, cluster)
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
