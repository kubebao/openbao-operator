package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	eventReasonPVCResize               = "PVCResize"
	eventReasonPVCResizeLeaderStepDown = "PVCResizeLeaderStepDown"
	eventReasonPVCResizePodRestart     = "PVCResizePodRestart"
	storageVolumeDataPrefix            = "data-"
	storageRequeueShort                = 5 * time.Second
)

// StorageResourceRuntime groups Kubernetes clients used by storage reconciliation.
type StorageResourceRuntime struct {
	Client    client.Client
	APIReader client.Reader
}

// StorageEventRuntime groups event emission dependencies for storage workflows.
type StorageEventRuntime struct {
	Recorder events.EventRecorder
}

// StorageDependencies provides external dependencies for storage reconciliation.
type StorageDependencies struct {
	Resources StorageResourceRuntime
	Events    StorageEventRuntime
}

type storageReconciler struct {
	deps StorageDependencies
}

// NewStorageReconciler creates a SubReconciler that handles PVC storage expansion workflows.
func NewStorageReconciler(deps StorageDependencies) SubReconciler {
	return &storageReconciler{deps: deps}
}

func (r *storageReconciler) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	return ReconcileStorage(ctx, logger, cluster, r.deps)
}

// ReconcileStorage validates and applies supported PVC storage expansion changes.
func ReconcileStorage(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	deps StorageDependencies,
) (recon.Result, error) {
	if cluster == nil {
		return recon.Result{}, nil
	}
	if deps.Resources.Client == nil {
		return recon.Result{}, fmt.Errorf("storage client is required")
	}

	desiredQty, desiredStorageClassName, err := desiredStorageSpec(cluster)
	if err != nil {
		return recon.Result{}, err
	}
	readDesiredQty, readDesiredStorageClassName, readPoolConfigured, err := desiredReadReplicaStorageSpec(cluster, desiredQty, desiredStorageClassName)
	if err != nil {
		return recon.Result{}, err
	}

	pvcs, err := listClusterPVCs(ctx, deps.Resources.Client, cluster)
	if err != nil {
		return recon.Result{}, err
	}
	if len(pvcs.Voters) == 0 && len(pvcs.ReadReplicas) == 0 {
		return recon.Result{}, nil
	}

	if err := validateStorageChangeAllowed("spec.storage", desiredQty, desiredStorageClassName, pvcs.Voters); err != nil {
		return recon.Result{}, err
	}
	if readPoolConfigured {
		if err := validateStorageChangeAllowed("spec.readReplicas.storage", readDesiredQty, readDesiredStorageClassName, pvcs.ReadReplicas); err != nil {
			return recon.Result{}, err
		}
	}

	patched, err := expandPVCs(ctx, deps.Resources.Client, deps.Events.Recorder, cluster, logger, desiredQty, pvcs.Voters)
	if err != nil {
		return recon.Result{}, err
	}
	if patched > 0 {
		logger.Info("Requested voter PVC storage expansion", "count", patched, "desired", desiredQty.String())
	}

	if readPoolConfigured {
		readPatched, err := expandPVCs(ctx, deps.Resources.Client, deps.Events.Recorder, cluster, logger, readDesiredQty, pvcs.ReadReplicas)
		if err != nil {
			return recon.Result{}, err
		}
		if readPatched > 0 {
			logger.Info("Requested read-replica PVC storage expansion", "count", readPatched, "desired", readDesiredQty.String())
		}
	}

	return recon.Result{}, nil
}

// StoragePodClient checks leadership at a specific Pod without credentials.
type StoragePodClient interface {
	IsLeader(ctx context.Context) (bool, error)
}

// StorageLeaderRuntime prepares an authenticated step-down only for the current leader.
type StorageLeaderRuntime interface {
	PrepareVoterStepDown(context.Context, *openbaov1alpha1.OpenBaoCluster, string) (portopenbao.LeaderStepDown, error)
}

// StoragePodClientFactory constructs pod-targeted OpenBao API clients.
type StoragePodClientFactory func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (StoragePodClient, error)

// StoragePodRuntime groups pod-targeted OpenBao client construction.
type StoragePodRuntime struct {
	ClientForPodFunc StoragePodClientFactory
}

// StorageResizeRestartDependencies provides dependencies for filesystem resize restarts.
type StorageResizeRestartDependencies struct {
	VoterGuard portworkload.VoterRestartGuard
	Leaders    StorageLeaderRuntime
	Resources  StorageResourceRuntime
	Events     StorageEventRuntime
	Pods       StoragePodRuntime
}

type storageResizeRestartReconciler struct {
	deps StorageResizeRestartDependencies
}

// NewStorageResizeRestartReconciler creates a SubReconciler that handles filesystem resize restarts.
func NewStorageResizeRestartReconciler(deps StorageResizeRestartDependencies) SubReconciler {
	return &storageResizeRestartReconciler{deps: deps}
}

func (r *storageResizeRestartReconciler) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	return ReconcileStorageResizeRestart(ctx, logger, cluster, r.deps)
}

// ReconcileStorageResizeRestart performs controlled pod restarts when PVC filesystem expansion is pending.
func ReconcileStorageResizeRestart(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	deps StorageResizeRestartDependencies,
) (recon.Result, error) {
	if cluster == nil || !cluster.Status.Initialized {
		return recon.Result{}, nil
	}
	if deps.Resources.Client == nil {
		return recon.Result{}, fmt.Errorf("storage restart client is required")
	}

	apiReader := deps.Resources.APIReader
	if apiReader == nil {
		apiReader = deps.Resources.Client
	}

	var pvcList corev1.PersistentVolumeClaimList
	if err := apiReader.List(ctx, &pvcList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(map[string]string{labelOpenBaoCluster: cluster.Name}),
	); err != nil {
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
			return recon.Result{}, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("failed to list PVCs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err))
		}
		return recon.Result{}, fmt.Errorf("failed to list PVCs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	pvcList.Items = filterPVCsByOwnerProof(pvcList.Items, cluster)

	pending := anyPVCFileSystemResizePending(pvcList.Items)
	if pending && (cluster.Spec.Maintenance == nil || !cluster.Spec.Maintenance.Enabled) {
		return recon.Result{}, operatorerrors.WithReason(
			constants.ReasonStorageRestartRequired,
			operatorerrors.WrapPermanentPrerequisitesMissing(fmt.Errorf(
				"PVC filesystem resize is pending and requires a pod restart; enable spec.maintenance.enabled=true to allow the operator to perform controlled restarts, or restart the pods manually",
			)),
		)
	}

	// A health wait can end the workload pass before it clears this warning.
	if status := cluster.Status.Workload; status != nil && status.LastError != nil &&
		status.LastError.Reason == constants.ReasonStorageRestartRequired {
		status.LastError = nil
	}
	if !pending || resizeRestartBlocked(cluster) {
		// Yield to the operation owner without blocking later workload steps.
		return recon.Result{}, nil
	}

	target, err := nextPodNeedingFSResizeRestart(ctx, apiReader, cluster, pvcList.Items)
	if err != nil {
		return recon.Result{}, err
	}
	if target == nil {
		return recon.Result{}, nil
	}

	return target.restartIfSafe(ctx, logger, cluster, apiReader, deps)
}

func (target *resizeRestartTarget) restartIfSafe(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	apiReader client.Reader,
	deps StorageResizeRestartDependencies,
) (recon.Result, error) {
	targetPod, sts := target.pod, target.owner
	voter := sts.Name == portworkload.StableVoterStatefulSetName(cluster)
	var replicas int32
	if voter {
		published, err := portworkload.VoterReplicaCount(sts)
		if err != nil {
			return recon.Result{RequeueAfter: storageRequeueShort}, nil
		}
		replicas = published
		// Let the ordinary rollout owner finish an in-flight replacement. A
		// requeue here would skip the rollout reconciler on every pass.
		if replicas > 1 && workloadsvc.VoterRolloutOwnsReplacements(cluster, sts) {
			return recon.Result{}, nil
		}
	}

	if !targetPod.DeletionTimestamp.IsZero() || !isPodReady(targetPod) {
		return recon.Result{RequeueAfter: storageRequeueShort}, nil
	}

	actions, err := clientForPod(ctx, cluster, targetPod.Name, deps.Pods.ClientForPodFunc)
	if err != nil {
		return recon.Result{}, operatorerrors.WrapTransientConnection(fmt.Errorf("failed to create OpenBao client for pod %s: %w", targetPod.Name, err))
	}

	isLeader, err := actions.IsLeader(ctx)
	if err != nil {
		return recon.Result{}, operatorerrors.WrapTransientConnection(fmt.Errorf("failed to check leadership for pod %s: %w", targetPod.Name, err))
	}
	if isLeader && !voter {
		return recon.Result{RequeueAfter: storageRequeueShort}, nil
	}

	leader, err := target.prepareVoterRestart(ctx, logger, cluster, deps, replicas, isLeader)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		logger.Info("Waiting for voters before filesystem resize restart", "pod", targetPod.Name, "reason", err.Error())
		return recon.Result{RequeueAfter: storageRequeueShort}, nil
	}
	if err != nil {
		return recon.Result{}, err
	}
	ok, err := target.stillPending(ctx, apiReader, cluster, leader != nil)
	if err != nil {
		return recon.Result{}, fmt.Errorf("confirm filesystem resize restart for %s: %w", targetPod.Name, err)
	}
	if !ok {
		return recon.Result{RequeueAfter: storageRequeueShort}, nil
	}

	if leader != nil {
		logger.Info("Stepping down leader before filesystem resize restart", "pod", targetPod.Name)
		if err := leader.StepDownLeader(ctx); err != nil {
			if stepDownRedirected(err) {
				// The selected Pod is now a standby. Recheck the voters next pass.
				return recon.Result{RequeueAfter: storageRequeueShort}, nil
			}
			return recon.Result{}, operatorerrors.WrapTransientConnection(fmt.Errorf("failed to step down leader %s before restart: %w", targetPod.Name, err))
		}
		if deps.Events.Recorder != nil {
			deps.Events.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, eventReasonPVCResizeLeaderStepDown, eventReasonPVCResizeLeaderStepDown, "Requested leader step-down for %s to complete filesystem resize", targetPod.Name)
		}
		return recon.Result{RequeueAfter: storageRequeueShort}, nil
	}
	if isLeader {
		logger.Info("Pod requires filesystem resize restart and is leader in a single-replica cluster; restarting without step-down", "pod", targetPod.Name)
	}

	logger.Info("Restarting pod to complete filesystem resize", "pod", targetPod.Name)
	if err := deps.Resources.Client.Delete(ctx, targetPod, client.Preconditions{
		UID: &targetPod.UID, ResourceVersion: &targetPod.ResourceVersion,
	}); err != nil && !apierrors.IsNotFound(err) {
		if operatorerrors.IsTransientKubernetesAPI(err) || apierrors.IsConflict(err) {
			return recon.Result{}, operatorerrors.WrapTransientKubernetesAPI(fmt.Errorf("failed to delete pod %s/%s for filesystem resize restart: %w", targetPod.Namespace, targetPod.Name, err))
		}
		return recon.Result{}, fmt.Errorf("failed to delete pod %s/%s for filesystem resize restart: %w", targetPod.Namespace, targetPod.Name, err)
	}

	if deps.Events.Recorder != nil {
		deps.Events.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, eventReasonPVCResizePodRestart, eventReasonPVCResizePodRestart, "Restarted pod %s to complete filesystem resize", targetPod.Name)
	}

	return recon.Result{RequeueAfter: storageRequeueShort}, nil
}

func stepDownRedirected(err error) bool {
	code, ok := portopenbao.StatusCode(err)
	return ok && code >= http.StatusMultipleChoices && code < http.StatusBadRequest
}

// Authenticate before checking readiness so a slow login cannot invalidate
// the final voter observation. Preparing the client does not transfer leadership.
func (target *resizeRestartTarget) prepareVoterRestart(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	deps StorageResizeRestartDependencies,
	replicas int32,
	isLeader bool,
) (portopenbao.LeaderStepDown, error) {
	if replicas <= 1 {
		return nil, nil // Read replicas and single voters require no Raft check.
	}
	if deps.VoterGuard == nil {
		return nil, fmt.Errorf("voter rollout guard is required for a filesystem resize restart")
	}
	// A pending scale request must not change the voter set we verify.
	live := cluster.DeepCopy()
	live.Spec.Replicas = replicas
	var leader portopenbao.LeaderStepDown
	if isLeader {
		if deps.Leaders == nil {
			return nil, fmt.Errorf("authenticated leader step-down is required for a filesystem resize restart")
		}
		var err error
		leader, err = deps.Leaders.PrepareVoterStepDown(ctx, live, target.pod.Name)
		if stepDownRedirected(err) {
			return nil, fmt.Errorf("%w: %s redirected step-down preparation", portworkload.ErrVoterRolloutWaiting, target.pod.Name)
		}
		if err != nil {
			return nil, operatorerrors.WrapTransientConnection(fmt.Errorf("prepare leader %s for restart: %w", target.pod.Name, err))
		}
		if leader == nil {
			return nil, fmt.Errorf("%w: %s is no longer the Raft leader", portworkload.ErrVoterRolloutWaiting, target.pod.Name)
		}
	}
	if err := deps.VoterGuard.CheckVoterRestart(ctx, logger, live, target.owner, target.pod.Name, isLeader); err != nil {
		return nil, err
	}
	return leader, nil
}

func filterPVCsByOwnerProof(pvcs []corev1.PersistentVolumeClaim, cluster *openbaov1alpha1.OpenBaoCluster) []corev1.PersistentVolumeClaim {
	owned := pvcs[:0]
	for i := range pvcs {
		pvc := pvcs[i]
		if resourceownership.HasOwnerProof(&pvc, cluster) {
			owned = append(owned, pvc)
		}
	}
	return owned
}
