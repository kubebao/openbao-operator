package openbaocluster

import (
	"context"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func (r *OpenBaoClusterReconciler) pauseForAdmissionDependencyLoss(ctx context.Context, logger logr.Logger, controllerName string) (ctrl.Result, bool) {
	if admission.UnsafeAdmissionDisabled() {
		return ctrl.Result{}, false
	}

	status, err := r.AdmissionTracker.Refresh(ctx)
	if err != nil {
		logger.Info("Admission policy dependency refresh failed; pausing reconciliation", "controller", controllerName, "error", err)
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, true
	}
	if status != nil && !status.OverallReady {
		logger.Info("Admission policy dependencies not ready; pausing reconciliation", "controller", controllerName, "summary", status.SummaryMessage())
		return ctrl.Result{RequeueAfter: constants.RequeueShort}, true
	}

	return ctrl.Result{}, false
}
