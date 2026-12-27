package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/net/http2"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	bootstrapmanager "github.com/kubebao/openbao-operator/internal/service/bootstrap"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	defaultImageVerificationFailurePolicyBlock = "Block"

	infraImageVerificationTimeout = 5 * time.Second
	infraRequeueShort             = 5 * time.Second
)

type verifyImageFunc func(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error)
type verifyOperatorImageFunc func(ctx context.Context, logger logr.Logger, verifier imageverify.Verifier, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error)
type imageVerificationEnabledFunc func(cluster *openbaov1alpha1.OpenBaoCluster) bool
type oidcDiscoveryStatusCodeFunc func(err error) (int, bool)
type ScaleDownPodClient interface {
	IsLeader(ctx context.Context) (bool, error)
	StepDownLeader(ctx context.Context) error
}
type ScaleDownPodClientFactory func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (ScaleDownPodClient, error)
type discoverOIDCConfigFunc func(ctx context.Context, cfg *rest.Config) (*OIDCConfig, error)

// InfraKubernetesRuntime groups Kubernetes-facing collaborators used by infra reconciliation.
type InfraKubernetesRuntime struct {
	Client            client.Client
	APIReader         client.Reader
	Scheme            *runtime.Scheme
	OperatorNamespace string
	Platform          string
}

// InfraOIDCRuntime groups OIDC discovery inputs and warmup state.
type InfraOIDCRuntime struct {
	RestConfig          *rest.Config
	OIDCIssuer          string
	OIDCDiscoveryURL    string
	OIDCDiscoveryCAPEM  string
	OIDCJWKSURL         string
	OIDCJWKSCAPEM       string
	OIDCJWTKeys         []string
	DiscoverOIDCConfig  discoverOIDCConfigFunc
	DiscoveryStatusCode oidcDiscoveryStatusCodeFunc
}

// InfraImageVerificationRuntime groups image verification collaborators.
type InfraImageVerificationRuntime struct {
	OperatorImageVerifier              imageverify.Verifier
	VerifyImageFunc                    verifyImageFunc
	VerifyOperatorImage                verifyOperatorImageFunc
	IsMainImageVerificationEnabled     imageVerificationEnabledFunc
	IsOperatorImageVerificationEnabled imageVerificationEnabledFunc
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
	OIDC              InfraOIDCRuntime
	InitManager       initmanagerport.Manager
	ImageVerification InfraImageVerificationRuntime
	Events            InfraEventRuntime
	Pods              InfraPodRuntime
	ScaleDown         InfraScaleDownRuntime
}

type infraReconciler struct {
	deps InfraDependencies
}

// NewInfraReconciler creates a SubReconciler that handles infrastructure orchestration.
func NewInfraReconciler(deps InfraDependencies) SubReconciler {
	return &infraReconciler{deps: deps}
}

// Reconcile implements the controller's sub-reconciler contract for infrastructure reconciliation.
func (r *infraReconciler) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	logger.V(1).Info("Reconciling infrastructure for OpenBaoCluster")

	maintenanceEnabled := cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled
	if !maintenanceEnabled {
		// Revoke access before validating workload changes. Omission from the workload
		// apply does not remove grants made by a metadata patch.
		if err := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); err != nil {
			return recon.Result{}, fmt.Errorf("failed to revoke workload maintenance authorization: %w", err)
		}
	}

	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, cluster.Spec.Version); err != nil {
		return recon.Result{}, err
	}
	if err := upgrade.ValidateImageRefMatchesVersion(cluster.Spec.Version, cluster.Spec.Image); err != nil {
		return recon.Result{}, err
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
		r.computeStatefulSetSpec(logger, cluster, "", ""), r.computeReadReplicaStatefulSetSpec(cluster, "", ""),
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
		return recon.Result{}, err
	}

	voterSpec := r.computeStatefulSetSpec(logger, cluster, resolvedImages.mainImage, resolvedImages.initImage)
	readSpec := r.computeReadReplicaStatefulSetSpec(cluster, resolvedImages.mainImage, resolvedImages.initImage)
	applyOperationalReadReplicaStageDown(cluster, &readSpec)

	voters, err := r.observeStatefulSet(ctx, cluster.Namespace, voterSpec)
	if err != nil {
		return recon.Result{}, err
	}
	var refreshOnly bool
	voters.spec.Replicas, refreshOnly = workloadsvc.VoterPublicationReplicas(cluster, voters.sts, voterSpec)
	wait, err := r.reconcileBeforeVoterScaleDown(ctx, logger, cluster, voters)
	if err != nil {
		return recon.Result{}, err
	}
	if wait {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}

	reads, err := r.observeStatefulSet(ctx, cluster.Namespace, readSpec)
	if err != nil {
		return recon.Result{}, err
	}
	readAction := planReadPool(voters, reads, refreshOnly)
	if readAction != holdReadPool && reads.shrinking() &&
		r.handleInterruptedScaleDown(ctx, logger, cluster, reads.sts, reads.spec.Replicas, true) {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	step, err := r.planScaleDown(ctx, cluster, &voters, &reads, readAction)
	if err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if target := step.target; target != nil {
		var voterRemoved bool
		if target == &reads {
			target.spec.Replicas, err = r.handleReadReplicaScaleDownSafety(ctx, cluster, target.spec.Replicas, target.sts)
		} else {
			target.spec.Replicas, voterRemoved, err = r.handleScaleDownSafety(ctx, cluster, target.spec.Replicas, target.sts)
		}
		if err != nil {
			return r.waitForScaleDown(ctx, logger, cluster, err, target == &reads)
		}
		if r.writeCountFirst(ctx, logger, cluster, step, voters.sts) {
			action := requireSameOperation
			if voterRemoved && target.spec.Replicas == 1 {
				action = finishTwoToOne
			}
			return r.applyReplicaOnlyDecrement(ctx, cluster, *target, action)
		}
		// Stop before reconciling other resources if a restore started
		// during peer removal. The writer also checks at the decrement.
		if err := r.checkScaleDown(ctx, cluster); err != nil {
			return recon.Result{}, err
		}
	}

	stagedRestartOrdering := applyReadFirstRestartOrdering(cluster, &voters, &reads)
	if err := r.guardAzureWorkloadIdentityStatefulSets(ctx, logger, cluster, voters, reads); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}

	effectiveOIDC, published, err := r.resolveOIDC(ctx, cluster)
	if err != nil {
		return r.recoverPublishedSelfInit(ctx, logger, cluster, voters.sts, published, err)
	}

	manager := r.newBootstrapManager(effectiveOIDC)
	configContent, err := manager.PrepareWorkload(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if err := r.newNetworkingManager().Reconcile(ctx, logger, cluster); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if err := r.newIdentityManager().Reconcile(ctx, logger, cluster); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if err := r.newWorkloadManager().Reconcile(ctx, logger, cluster, configContent, voters.spec); err != nil {
		return r.handleVoterWorkloadError(ctx, logger, cluster, err)
	}
	if readAction != reconcileReads {
		// Observe the voter publication before preparing a read removal.
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	wait, err = r.reconcileReadPool(ctx, logger, cluster, manager, voters.spec, reads)
	if err != nil {
		return recon.Result{}, err
	}
	if wait {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if voters.staged(cluster, cluster.Spec.Replicas) {
		logger.Info(
			"Staged scale down step applied; requeueing to continue safe replica reduction",
			"appliedStatefulSetReplicas", voters.spec.Replicas,
			"desiredReplicas", cluster.Spec.Replicas,
		)
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if reads.staged(cluster, readSpec.Replicas) {
		logger.Info(
			"Staged read-replica scale down step applied; requeueing to continue safe replica reduction",
			"appliedStatefulSetReplicas", reads.spec.Replicas,
			"desiredReplicas", readCurrentDesiredReplicas(cluster),
		)
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if stagedRestartOrdering {
		logger.Info("Read-pool restart ordering is still in progress; requeueing before voter restart rollout continues")
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}

	return recon.Result{}, nil
}

func (r *infraReconciler) reconcileReadPool(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	manager *bootstrapmanager.Manager, voters workloadsvc.StatefulSetSpec, reads guardedStatefulSet,
) (bool, error) {
	if reads.spec.SkipReconciliation {
		wait, err := r.reconcileDisabledReadReplicas(ctx, logger, cluster, reads)
		if err != nil {
			return false, r.mapManagerReconcileError(err)
		}
		return wait, nil
	}
	content, err := manager.RenderConfig(cluster, bootstrapReadReplicaRenderOptions(cluster, voters))
	if err != nil {
		return false, err
	}
	if err := r.newWorkloadManager().Reconcile(ctx, logger, cluster, content, reads.spec); err != nil {
		return false, r.mapManagerReconcileError(err)
	}
	return false, nil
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
	if operatorerrors.IsTransientKubernetesAPI(err) || interruptedRead(err) {
		return fmt.Errorf("%w: %w", errTransientRead, err)
	}
	return err
}

func interruptedRead(err error) bool {
	// An API status can quote a connection failure in its message.
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return false
	}
	// Once the headers arrive, client-go can return a wrapped stream
	// reset or a closed connection while reading the response body.
	var streamErr http2.StreamError
	return operatorerrors.IsTransientConnection(err) || errors.As(err, &streamErr) ||
		utilnet.IsProbableEOF(err) || utilnet.IsHTTP2ConnectionLost(err)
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

func readCurrentDesiredReplicas(cluster *openbaov1alpha1.OpenBaoCluster) int32 {
	if cluster == nil || cluster.Spec.ReadReplicas == nil {
		return 0
	}
	return cluster.Spec.ReadReplicas.Replicas
}

func bootstrapReadReplicaRenderOptions(cluster *openbaov1alpha1.OpenBaoCluster, voterSpec workloadsvc.StatefulSetSpec) bootstrapmanager.RenderOptions {
	return bootstrapmanager.RenderOptions{
		RetryJoinLabelSelector: selectorString(resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, voterSpec.Revision)),
		RetryJoinAsNonVoter:    true,
	}
}

func selectorString(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}

	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", key, labels[key]))
	}
	return strings.Join(parts, ",")
}

func (r *infraReconciler) handleVoterWorkloadError(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, err error,
) (recon.Result, error) {
	pending := errors.Is(err, portworkload.ErrVoterTemplateRolloutPending)
	// A failed reader health request must still reach the retry path.
	if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled &&
		(pending || errors.Is(err, workloadsvc.ErrReaderVersionUnavailable)) {
		if syncErr := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); syncErr != nil {
			return recon.Result{}, errors.Join(err, fmt.Errorf("reconcile maintenance during voter template hold: %w", syncErr))
		}
	}
	if pending {
		logger.Info("Deferring the new voter template until the current rollout finishes")
		if r.deps.Events.Recorder != nil {
			r.deps.Events.Recorder.Eventf(cluster, nil, "Normal", constants.ReasonVoterRolloutWaiting,
				"ReconcileInfrastructure", "%s", err.Error())
		}
		return recon.Result{}, nil // Continue init, unseal and the existing rollout.
	}
	return recon.Result{}, r.mapManagerReconcileError(err)
}
