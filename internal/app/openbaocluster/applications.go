package openbaocluster

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/deletionops"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ApplicationsConfig contains the already-wired collaborators used by the
// Lifecycle and Health controller-runtime controllers.
type ApplicationsConfig struct {
	Client                   client.Client
	APIReader                client.Reader
	WorkloadReconcilers      []SubReconciler
	PolicyReconciler         SubReconciler
	WorkloadPolicy           WorkloadResultPolicy
	Operations               *Operations
	StatusDependencies       StatusDependencies
	StatusIntegration        StatusIntegrationDependencies
	InitializationConfigured bool
}

// Applications is the prebuilt OpenBaoCluster application boundary consumed
// by the controller package.
type Applications struct {
	config ApplicationsConfig
	bind   func(*LifecyclePass)
}

// LifecyclePass connects repair to operations for a single cluster observation.
// Only the two reconcilers that exchange the candidate need a local copy.
type LifecyclePass struct {
	config ApplicationsConfig
	next   portworkload.UpgradeCandidate
}

func (a *Applications) StartPass() *LifecyclePass {
	if a == nil {
		return nil
	}
	pass := &LifecyclePass{config: a.config}
	if a.bind != nil {
		a.bind(pass)
	}
	return pass
}

// NewApplications constructs the prebuilt OpenBaoCluster application boundary.
func NewApplications(config ApplicationsConfig) *Applications {
	return &Applications{config: config}
}

// ReconcileWorkload executes workload orchestration with its configured steps.
func (a *LifecyclePass) ReconcileWorkload(
	ctx context.Context,
	logger logr.Logger,
	original *openbaov1alpha1.OpenBaoCluster,
	cluster *openbaov1alpha1.OpenBaoCluster,
	recordError ErrorRecorder,
) (recon.Result, error) {
	if a == nil || a.config.Client == nil {
		return recon.Result{}, fmt.Errorf("workload application client is required")
	}

	a.next = portworkload.UpgradeCandidate{}
	if cluster != nil && cluster.Annotations[constants.AnnotationRestoreHold] != "" {
		return recon.Result{}, nil
	}
	result, err := RunWorkloadReconcilers(
		ctx,
		a.config.APIReader,
		a.config.Client,
		logger,
		original,
		cluster,
		a.config.WorkloadReconcilers,
		a.config.PolicyReconciler,
		recordError,
		a.config.WorkloadPolicy,
	)
	if err != nil || cluster.Status.Workload == nil || cluster.Status.Workload.LastError != nil {
		a.next.PublishVoters = nil
	}
	return result, err
}

// ReconcileOperations advances eligible operations after repair.
func (a *LifecyclePass) ReconcileOperations(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	recordError ErrorRecorder,
) (recon.Result, error) {
	if a == nil || a.config.Operations == nil {
		return recon.Result{}, fmt.Errorf("operations are required")
	}

	if cluster != nil && cluster.Annotations[constants.AnnotationRestoreHold] != "" {
		return recon.Result{}, nil
	}

	defer func() { a.next = portworkload.UpgradeCandidate{} }()
	return a.config.Operations.Reconcile(ctx, logger, cluster, a.config.WorkloadPolicy, recordError)
}

// GatherStatusState observes the runtime state used by status evaluation.
func (a *Applications) GatherStatusState(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (*StatusState, error) {
	if a == nil {
		return nil, fmt.Errorf("status application is required")
	}
	return a.config.StatusDependencies.GatherState(ctx, logger, cluster)
}

// HandleDeletion executes the application-owned deletion workflow.
func (a *Applications) HandleDeletion(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, error) {
	if a == nil {
		return recon.Result{}, fmt.Errorf("deletion application is required")
	}
	if cluster != nil && cluster.Annotations[constants.AnnotationRestoreHold] != "" {
		return recon.Result{}, fmt.Errorf("cluster remains held for administrator restore recovery")
	}
	return deletionops.Handle(ctx, logger, deletionops.Dependencies{
		Client: a.config.Client, APIReader: a.config.APIReader,
	}, cluster)
}

// InitializationConfigured reports whether initialization orchestration is available.
func (a *Applications) InitializationConfigured() bool {
	return a != nil && a.config.InitializationConfigured
}
