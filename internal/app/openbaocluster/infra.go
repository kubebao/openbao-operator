package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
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

	infraOpenBaoImageRepoEnv = "RELATED_IMAGE_OPENBAO"
	infraDefaultOpenBaoImage = "openbao/openbao"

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
	if maintenanceEnabled && (errors.Is(err, portopenbao.ErrAuditFileStorageMountBoundary) ||
		errors.Is(err, workloadsvc.ErrAuditFileStorageStatefulSetRequiresRecreate)) {
		// Allow maintenance on existing workloads without applying the rejected template.
		if syncErr := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); syncErr != nil {
			return result, errors.Join(err, fmt.Errorf("failed to reconcile maintenance while audit file storage is blocked: %w", syncErr))
		}
	}
	return result, err
}

func (r *infraReconciler) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	resolvedImages, err := r.resolveVerifiedImages(ctx, logger, cluster)
	if err != nil {
		return recon.Result{}, err
	}

	spec := r.computeStatefulSetSpec(logger, cluster, resolvedImages.mainImage, resolvedImages.initImage)
	readSpec := r.computeReadReplicaStatefulSetSpec(cluster, resolvedImages.mainImage, resolvedImages.initImage)
	stagedScaleDown := false
	stagedReadReplicaScaleDown := false
	stagedRestartOrdering := false
	applyOperationalReadReplicaStageDown(cluster, &readSpec)

	currentSTS, currentSTSFound, err := r.observeStatefulSet(ctx, cluster.Namespace, spec.Name)
	if err != nil {
		return recon.Result{}, err
	}
	var refreshOnly bool
	spec.Replicas, refreshOnly = workloadsvc.VoterPublicationReplicas(cluster, currentSTS, spec.Replicas)
	voters := guardedStatefulSet{found: currentSTSFound, sts: currentSTS, spec: spec}
	wait, err := r.reconcileBeforeVoterScaleDown(ctx, logger, cluster, voters)
	if err != nil {
		return recon.Result{}, err
	}
	if wait {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	readCurrentSTS, readCurrentSTSFound, err := r.observeStatefulSet(ctx, cluster.Namespace, readSpec.Name)
	if err != nil {
		return recon.Result{}, err
	}
	checkReadScaleDown := readCurrentSTSFound && !refreshOnly
	if checkReadScaleDown && r.handleInterruptedScaleDown(ctx, logger, cluster, readCurrentSTS, readSpec.Replicas, true) {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}

	reads := guardedStatefulSet{found: readCurrentSTSFound, sts: readCurrentSTS, spec: readSpec}
	if err := r.guardAuditFileStorageScaleDown(cluster, voters, reads); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}
	if currentSTSFound {
		appliedReplicas, err := r.handleScaleDownSafety(ctx, cluster, spec.Replicas, currentSTS)
		if err != nil {
			return scaleDownWaitResult(logger, err, false), nil
		}
		spec.Replicas = appliedReplicas
		stagedScaleDown = cluster.Status.Initialized && spec.Replicas > cluster.Spec.Replicas
	}

	votersOnly := refreshOnly || voters.deferReadScaleDown(reads)
	if readCurrentSTSFound && !votersOnly {
		declaredReadReplicas := readSpec.Replicas
		appliedReplicas, err := r.handleReadReplicaScaleDownSafety(ctx, cluster, declaredReadReplicas, readCurrentSTS)
		if err != nil {
			return scaleDownWaitResult(logger, err, true), nil
		}
		readSpec.Replicas = appliedReplicas
		stagedReadReplicaScaleDown = cluster.Status.Initialized && readSpec.Replicas > declaredReadReplicas
	}

	stagedRestartOrdering = r.applyReadFirstRestartOrdering(cluster, &spec, &readSpec, currentSTS, currentSTSFound, readCurrentSTS, readCurrentSTSFound)

	if err := r.guardAzureWorkloadIdentityStatefulSets(ctx, logger, cluster,
		guardedStatefulSet{found: currentSTSFound, sts: currentSTS, spec: spec},
		guardedStatefulSet{found: readCurrentSTSFound, sts: readCurrentSTS, spec: readSpec},
	); err != nil {
		return recon.Result{}, r.mapManagerReconcileError(err)
	}

	effectiveOIDC, err := r.resolveOIDC(ctx, cluster)
	if err != nil {
		return recon.Result{}, err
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
	if err := r.newWorkloadManager().Reconcile(ctx, logger, cluster, configContent, spec); err != nil {
		return r.handleVoterWorkloadError(ctx, logger, cluster, err)
	}
	if votersOnly {
		// Observe the voter publication before preparing a read removal.
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	wait, err = r.reconcileReadPool(ctx, logger, cluster, manager, spec,
		guardedStatefulSet{found: readCurrentSTSFound, sts: readCurrentSTS, spec: readSpec})
	if err != nil {
		return recon.Result{}, err
	}
	if wait {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if stagedScaleDown {
		logger.Info(
			"Staged scale down step applied; requeueing to continue safe replica reduction",
			"appliedStatefulSetReplicas", spec.Replicas,
			"desiredReplicas", cluster.Spec.Replicas,
		)
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if stagedReadReplicaScaleDown {
		logger.Info(
			"Staged read-replica scale down step applied; requeueing to continue safe replica reduction",
			"appliedStatefulSetReplicas", readSpec.Replicas,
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
		wait, err := r.reconcileDisabledReadReplicas(ctx, logger, cluster, reads.spec, reads.sts, reads.found)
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

func (r *infraReconciler) observeStatefulSet(ctx context.Context, namespace, name string) (*appsv1.StatefulSet, bool, error) {
	reader := r.deps.Kubernetes.APIReader
	if reader == nil {
		reader = r.deps.Kubernetes.Client
	}
	sts := &appsv1.StatefulSet{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sts)
	switch {
	case err == nil:
		return sts, true, nil
	case apierrors.IsNotFound(err):
		return nil, false, nil
	default:
		return nil, false, operatorerrors.WrapTransientKubernetesAPI(err)
	}
}

type guardedStatefulSet struct {
	found bool
	sts   *appsv1.StatefulSet
	spec  workloadsvc.StatefulSetSpec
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
		if !guarded.found {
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
	if errors.Is(err, portworkload.ErrVoterTemplateRolloutPending) {
		if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
			if syncErr := r.newWorkloadManager().ReconcileOwnedMaintenance(ctx, cluster); syncErr != nil {
				return recon.Result{}, fmt.Errorf("reconcile maintenance during voter template hold: %w", syncErr)
			}
		}
		logger.Info("Deferring the new voter template until the current rollout finishes")
		if r.deps.Events.Recorder != nil {
			r.deps.Events.Recorder.Eventf(cluster, nil, "Normal", constants.ReasonVoterRolloutWaiting,
				"ReconcileInfrastructure", "%s", err.Error())
		}
		return recon.Result{}, nil // Continue init, unseal and the existing rollout.
	}
	return recon.Result{}, r.mapManagerReconcileError(err)
}
