package openbaorestore

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/restore"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// RestoreReconciler coordinates restore lifecycle transitions for OpenBaoRestore resources.
type RestoreReconciler interface {
	Reconcile(ctx context.Context, logger logr.Logger, restoreResource *openbaov1alpha1.OpenBaoRestore) (recon.Result, error)
}

// ReconcileOpenBaoRestore delegates lifecycle orchestration to the restore manager.
func ReconcileOpenBaoRestore(
	ctx context.Context,
	restoreResource *openbaov1alpha1.OpenBaoRestore,
	logger logr.Logger,
	restoreManager RestoreReconciler,
) (recon.Result, error) {
	if restoreManager == nil {
		return recon.Result{}, fmt.Errorf("restore manager is required")
	}
	if restoreResource == nil {
		return recon.Result{}, fmt.Errorf("restore resource is required")
	}

	logger = logger.WithValues(
		"restore", restoreResource.Name,
		"namespace", restoreResource.Namespace,
		"cluster", restoreResource.Spec.Cluster,
		"phase", restoreResource.Status.Phase,
	)
	logger.Info("Reconciling OpenBaoRestore")

	result, err := restoreManager.Reconcile(ctx, logger, restoreResource)
	if err != nil {
		logger.Error(err, "Reconciliation failed")
		return result, err
	}

	if result.RequeueAfter > 0 {
		logger.V(1).Info("Requeuing reconciliation", "requeueAfter", result.RequeueAfter)
	}

	return result, nil
}

// CanContinueWithoutAdmission reports whether reconciliation can only observe
// and drain an execution that crossed its durable creation boundary. The
// restore manager does not create a Job from any of these states.
func CanContinueWithoutAdmission(restoreResource *openbaov1alpha1.OpenBaoRestore) bool {
	if restoreResource == nil {
		return false
	}

	// Managed Resume mutates workloads. It needs the current acknowledgement
	// and controller-only restart-status policy; observation and Abandon can drain.
	if restoreResource.Status.Phase == openbaov1alpha1.RestorePhaseUnknown &&
		restore.PendingRecoveryAction(restoreResource, string(restoreResource.UID)) == openbaov1alpha1.RestoreAdministratorResume {
		return false
	}

	// Deletion may drain unsubmitted work and release finalizers, but it must
	// not bypass the managed Resume check above.
	if !restoreResource.DeletionTimestamp.IsZero() {
		return true
	}
	if !restore.ExecutionCommitted(restoreResource.Status.Execution) {
		return false
	}

	return restoreResource.Status.Phase == openbaov1alpha1.RestorePhaseRunning ||
		restoreResource.Status.Phase == openbaov1alpha1.RestorePhaseCompleted ||
		restoreResource.Status.Phase == openbaov1alpha1.RestorePhaseFailed ||
		restoreResource.Status.Phase == openbaov1alpha1.RestorePhaseUnknown
}

// RestoreDependencies contains the runtime inputs needed to build the restore reconciler.
type RestoreDependencies struct {
	Client                client.Client
	APIReader             client.Reader
	Scheme                *runtime.Scheme
	Recorder              events.EventRecorder
	OperatorImageVerifier imageverify.Verifier
	Platform              string
	ClientConfig          portopenbao.ClientConfig
	RecoveryClientFor     restore.RecoveryClientFactory
}

type restoreManagerAdapter struct {
	manager *restore.Manager
}

func (a restoreManagerAdapter) Reconcile(ctx context.Context, logger logr.Logger, restoreResource *openbaov1alpha1.OpenBaoRestore) (recon.Result, error) {
	result, err := a.manager.Reconcile(ctx, logger, restoreResource)
	return recon.Result{RequeueAfter: result.RequeueAfter}, err
}

// NewRestoreReconciler constructs the restore reconciler used by the controller.
func NewRestoreReconciler(deps RestoreDependencies) RestoreReconciler {
	workloads := workload.NewManager(deps.Client, deps.Scheme, deps.Platform).WithReader(deps.APIReader)
	applyHandoff := func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, statefulSetUID types.UID) (string, error) {
		managed := cluster.DeepCopy()
		delete(managed.Annotations, constants.AnnotationRestoreOrigin)
		config, err := configuration.Render(managed, configuration.RenderOptions{})
		if err != nil {
			return "", err
		}
		configHash, err := workloads.ApplyRestoreHandoff(ctx, cluster, statefulSetUID, config)
		var blocked *workload.RestoreHandoffBlockedError
		if errors.As(err, &blocked) {
			return "", restore.RetainedTargetBlocked(blocked.Message)
		}
		return configHash, err
	}

	return restoreManagerAdapter{
		manager: restore.NewManager(
			deps.Client,
			deps.Scheme,
			deps.Recorder,
			deps.OperatorImageVerifier,
			deps.Platform,
			deps.ClientConfig,
		).WithReader(deps.APIReader).WithRecoveryClientFactory(deps.RecoveryClientFor).WithRetainedTargetHandoff(applyHandoff),
	}
}
