package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	bootstrapmanager "github.com/kubebao/openbao-operator/internal/service/bootstrap"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	infraImageVerificationTimeout = 5 * time.Second
	infraRequeueShort             = 5 * time.Second
)

type ScaleDownPodClient interface {
	IsLeader(ctx context.Context) (bool, error)
	StepDownLeader(ctx context.Context) error
}
type ScaleDownPodClientFactory func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (ScaleDownPodClient, error)

// InfraKubernetesRuntime groups Kubernetes-facing collaborators used by infra reconciliation.
type InfraKubernetesRuntime struct {
	Client            client.Client
	APIReader         client.Reader
	Scheme            *runtime.Scheme
	OperatorNamespace string
	Platform          string
}

// InfraEventRuntime groups event emission dependencies.
type InfraEventRuntime struct {
	Recorder events.EventRecorder
}

// InfraPodRuntime groups pod-targeted OpenBao client construction.
type InfraPodRuntime struct {
	ClientForPodFunc ScaleDownPodClientFactory
}

// InfraScaleDownRuntime groups authenticated Raft membership operations used
// to stage safe scale-downs.
type InfraScaleDownRuntime struct {
	Runtime            initmanagerport.ScaleDownRuntime
	ReadReplicaRuntime initmanagerport.ReadReplicaScaleDownRuntime
	Membership         StatusMembershipRuntime
}

// InfraDependencies provides external dependencies for infrastructure reconciliation.
type InfraDependencies struct {
	Kubernetes        InfraKubernetesRuntime
	OIDC              RuntimeOIDCConfig
	InitManager       initmanagerport.Manager
	ImageVerification RuntimeImageVerificationConfig
	Events            InfraEventRuntime
	Pods              InfraPodRuntime
	ScaleDown         InfraScaleDownRuntime
}

type infraReconciler struct {
	next *portworkload.UpgradeCandidate
	deps InfraDependencies
}

// NewInfraReconciler creates a SubReconciler that handles infrastructure orchestration.
func NewInfraReconciler(deps InfraDependencies) *infraReconciler {
	return &infraReconciler{deps: deps}
}

// WithCandidate sends new version changes to the rolling operation in this pass.
func (r infraReconciler) WithCandidate(next *portworkload.UpgradeCandidate) *infraReconciler {
	r.next = next
	return &r
}

// Reconcile implements the controller's sub-reconciler contract for infrastructure reconciliation.
func (r *infraReconciler) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	result, err := r.reconcileInfrastructure(ctx, logger, cluster)
	if cluster.Status.Initialized && (err != nil || result.RequeueAfter > 0) {
		// Restore only the routes the existing installation can still use.
		if repairErr := r.newNetworkingManager().RepairInstallation(ctx, logger, cluster); repairErr != nil {
			return recon.Result{RequeueAfter: infraRequeueShort}, errors.Join(err, fmt.Errorf("repair installed networking: %w", repairErr))
		}
	}
	return result, err
}

func (r *infraReconciler) reconcileInfrastructure(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	logger.V(1).Info("Reconciling infrastructure for OpenBaoCluster")

	maintenanceEnabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	if !maintenanceEnabled {
		// Revoke access before validating workload changes. Omission from the workload
		// apply does not remove grants made by a metadata patch.
		if err := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); err != nil {
			return recon.Result{}, fmt.Errorf("failed to revoke workload maintenance authorization: %w", err)
		}
	}

	if awaitingVersion(cluster) {
		return recon.Result{}, operatorerrors.WithReason(constants.ReasonPrerequisitesMissing, fmt.Errorf("waiting for the installed OpenBao version from the voter StatefulSet and Pod"))
	}
	target := portworkload.RollingInputsFor(cluster)
	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, target.Version); err != nil {
		return recon.Result{}, errors.Join(err, r.repairPoolConfigs(ctx, cluster))
	}
	if err := upgrade.ValidateImageRefMatchesVersion(target.Version, target.Image); err != nil {
		return recon.Result{}, errors.Join(err, r.repairPoolConfigs(ctx, cluster))
	}

	result, err := r.reconcile(ctx, logger, cluster)
	if errors.Is(err, errScaleDownChanged) {
		logger.Info("Waiting for a fresh scale-down decision")
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if maintenanceEnabled {
		// Allow maintenance on existing workloads without applying the rejected template.
		var syncErr error
		switch {
		case errors.Is(err, portopenbao.ErrStaticUnsealSourceUnverified):
			syncErr = r.grantStaticUnsealHoldMaintenance(ctx, logger, cluster)
		case errors.Is(err, portopenbao.ErrAuditFileStorageMountBoundary),
			errors.Is(err, workloadsvc.ErrAuditFileStorageStatefulSetRequiresRecreate):
			syncErr = r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster)
		}
		if syncErr != nil {
			return result, errors.Join(err, fmt.Errorf("failed to reconcile maintenance while the workload is blocked: %w", syncErr))
		}
	}
	return result, err
}

// grantStaticUnsealHoldMaintenance replaces the grant that a publication would
// have made. A pool from an earlier release first needs its owner UID recorded,
// because a grant requires it. Both writes need current authority.
func (r *infraReconciler) grantStaticUnsealHoldMaintenance(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	manager := r.newWorkloadManager()
	for _, spec := range []workloadsvc.StatefulSetSpec{
		r.computeStatefulSetSpec(cluster, "", ""), r.computeReadReplicaStatefulSetSpec(cluster, "", ""),
	} {
		pool, err := r.observeStatefulSet(ctx, cluster.Namespace, spec)
		if err != nil {
			return err
		}
		if pool.sts == nil {
			continue
		}
		if _, recorded := pool.sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; recorded {
			continue
		}
		// An ineligible pool gets no grant. The hold retries any other failure.
		if err := manager.RecordLegacyOwner(ctx, cluster, pool.sts); err != nil {
			logger.Info("Did not record the owner UID for maintenance", "statefulset", pool.sts.Name, "reason", err.Error())
		}
	}
	// This checks the cluster again and lists the pools again before it grants.
	err := r.grantScaleDownMaintenance(ctx, cluster)
	if errors.Is(err, errScaleDownChanged) {
		logger.Info("Waiting for current authority before granting maintenance")
		return nil
	}
	return err
}

func (r *infraReconciler) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	resolvedImages, err := r.resolveVerifiedImages(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, errors.Join(err, r.repairPoolConfigs(ctx, cluster))
	}

	voterSpec := r.computeStatefulSetSpec(cluster, resolvedImages.mainImage, resolvedImages.initImage)
	voterSpec.VoterImageSource = resolvedImages.mainSource
	readSpec := r.computeReadReplicaStatefulSetSpec(cluster, resolvedImages.mainImage, resolvedImages.initImage)

	voters, err := r.observeStatefulSet(ctx, cluster.Namespace, voterSpec)
	if err != nil {
		return recon.Result{}, err
	}
	workload := r.newWorkloadManager()
	if sts := voters.sts; sts != nil && sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType && portworkload.VoterPartition(sts) == 0 && cluster.Status.Upgrade == nil && cluster.Status.RollingPreparation() == nil {
		// A previous removal can leave one unavailable member. Finish the
		// acknowledged decrement before requiring a healthy migration source.
		if voters.shrinking() && r.handleInterruptedScaleDown(ctx, logger, cluster, sts, voterSpec.Replicas, false) {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
		reads, err := r.observeStatefulSet(ctx, cluster.Namespace, readSpec)
		if err != nil {
			return recon.Result{}, err
		}
		if reads.shrinking() && r.handleInterruptedScaleDown(ctx, logger, cluster, reads.sts, readSpec.Replicas, true) {
			return recon.Result{RequeueAfter: infraRequeueShort}, nil
		}
	}
	if changed, err := workload.AdoptVoters(ctx, cluster, voters.sts); changed || err != nil {
		return recon.Result{RequeueAfter: infraRequeueShort}, err
	}
	plan := workloadsvc.AssessVoters(cluster, voters.sts, voterSpec)
	if accepted := portworkload.Transition(cluster); accepted != nil {
		if voters.sts == nil || string(voters.sts.UID) != accepted.VoterUID {
			return recon.Result{}, fmt.Errorf("cannot verify the authorized voter pool")
		}
		if cluster.Status.Upgrade.CompletedAt != nil || cluster.Status.Upgrade.Failure != nil && upgrade.PendingRetry(cluster) == "" {
			return recon.Result{}, nil
		}
		actual, err := portworkload.RollingTarget(voters.sts)
		if err != nil {
			return recon.Result{}, err
		}
		if actual == accepted.VoterTarget && cluster.Status.Upgrade.Failure == nil &&
			(accepted.VoterCorrection && actual == accepted.VoterSource || voters.sts.Annotations[constants.AnnotationPoolAttempt] == cluster.Status.Upgrade.ExecutionID) {
			// Resume from the stored publication even when spec now renders a different template.
			return recon.Result{}, r.repairPoolConfigs(ctx, cluster)
		}
		plan = workloadsvc.VoterChange{Action: workloadsvc.PrepareVoterUpgrade, Replicas: accepted.Replicas}
		readSpec.Replicas, readSpec.SkipReconciliation = accepted.ReadReplicas, accepted.ReadReplicas == 0
	}
	voters.spec.Replicas = plan.Replicas
	if wait, err := r.prepareVoters(ctx, logger, cluster, voters, plan); err != nil || wait {
		return recon.Result{RequeueAfter: infraRequeueShort}, err
	}

	reads, err := r.observeStatefulSet(ctx, cluster.Namespace, readSpec)
	if err != nil {
		return recon.Result{}, err
	}
	publication := poolPublication{
		infra: r, workload: workload, voters: voters, reads: reads, plan: plan,
		change: assessPools(voters, reads, plan.RefreshOnly()),
	}
	return publication.reconcile(ctx, logger, cluster)
}

func (r *infraReconciler) observeStatefulSet(ctx context.Context, namespace string, spec workloadsvc.StatefulSetSpec) (guardedStatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	err := r.infraReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.Name}, sts)
	switch {
	case err == nil:
		return guardedStatefulSet{sts: sts, spec: spec}, nil
	case apierrors.IsNotFound(err):
		return guardedStatefulSet{spec: spec}, nil
	default:
		return guardedStatefulSet{}, infraReadError(err)
	}
}

func infraReadError(err error) error {
	// Classify the read before wrapping all failures for reconciliation.
	return operatorerrors.WrapTransientKubernetesAPI(classifyReadError(err))
}

var errTransientRead = errors.New("temporary Kubernetes read failure")

func classifyReadError(err error) error {
	if operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsInterruptedResponse(err) {
		return fmt.Errorf("%w: %w", errTransientRead, err)
	}
	return err
}

// guardedStatefulSet pairs the live StatefulSet, if present, with the spec
// this reconciliation can publish.
type guardedStatefulSet struct {
	sts  *appsv1.StatefulSet
	spec workloadsvc.StatefulSetSpec
}

// guardAzureWorkloadIdentityStatefulSets holds existing StatefulSets whose token projection
// does not match the spec. The seal configuration rendered next is shared by every Pod, so
// the reconcile stops before it is written. Every held StatefulSet is guarded, not only the
// first, so all of them can be deleted in one maintenance window.
func (r *infraReconciler) guardAzureWorkloadIdentityStatefulSets(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	statefulSets ...guardedStatefulSet,
) error {
	var held []error
	for _, guarded := range statefulSets {
		if guarded.sts == nil {
			continue
		}
		err := r.newWorkloadManager().GuardAzureWorkloadIdentityStatefulSet(ctx, logger, cluster, guarded.sts, guarded.spec)
		switch {
		case errors.Is(err, workloadsvc.ErrAzureWorkloadIdentityStatefulSetRequiresRecreate):
			held = append(held, err)
		case err != nil:
			return err
		}
	}
	return errors.Join(held...)
}

func (r *infraReconciler) repairPoolConfigs(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if !portworkload.RepairAllowed(cluster) {
		return nil
	}
	voters := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Revision: portworkload.StableVoterRevision(cluster)}
	readers := workloadsvc.StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica}
	m := r.newWorkloadManager()
	render := r.newBootstrapManager(nil).RenderConfig
	return errors.Join(
		m.RepairPoolConfig(ctx, cluster, voters, func() (string, error) { return render(cluster, bootstrapmanager.RenderOptions{}) }),
		m.RepairPoolConfig(ctx, cluster, readers, func() (string, error) { return render(cluster, bootstrapReadReplicaRenderOptions(cluster, voters)) }),
	)
}

func bootstrapReadReplicaRenderOptions(cluster *openbaov1alpha1.OpenBaoCluster, voterSpec workloadsvc.StatefulSetSpec) bootstrapmanager.RenderOptions {
	return bootstrapmanager.RenderOptions{
		RetryJoinLabelSelector: labels.Set(resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, voterSpec.Revision)).String(),
		RetryJoinAsNonVoter:    true,
	}
}

func (r *infraReconciler) handleVoterWorkloadError(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, err error,
) error {
	pending := errors.Is(err, portworkload.ErrVoterTemplateRolloutPending)
	if pending && cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		if syncErr := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); syncErr != nil {
			return errors.Join(err, fmt.Errorf("reconcile maintenance during voter template hold: %w", syncErr))
		}
	}
	if pending {
		logger.Info("Deferring the new voter template until the current rollout finishes")
		if r.deps.Events.Recorder != nil {
			r.deps.Events.Recorder.Eventf(cluster, nil, "Normal", constants.ReasonVoterRolloutWaiting,
				"ReconcileInfrastructure", "%s", err.Error())
		}
		return nil // Continue init, unseal and the existing rollout.
	}
	return r.mapManagerReconcileError(err)
}
