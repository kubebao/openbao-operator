package statusops

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// PodObserver exposes pod-local health observation used for read-serving state.
type PodObserver interface {
	Health(ctx context.Context) (*portopenbao.HealthStatus, error)
}

// PodObserverFactory constructs pod-local observers for OpenBao pods.
type PodObserverFactory func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (PodObserver, error)

// MembershipRuntime exposes authenticated raft membership reads.
type MembershipRuntime interface {
	ReadRaftConfiguration(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error)
	ReadRaftAutopilotState(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error)
}

// GatherState performs API calls to observe cluster state for status computation.
func GatherState(
	ctx context.Context,
	logger logr.Logger,
	reader client.Reader,
	podObserverFactory PodObserverFactory,
	membershipRuntime MembershipRuntime,
	cluster *openbaov1alpha1.OpenBaoCluster,
	voterReader client.Reader,
) (*StatusState, error) {
	state := &StatusState{}

	// Compute upgrade state from cluster.Status.
	state.UpgradeFailed = upgrade.UpgradeFailed(cluster.Status.Upgrade)
	state.UpgradeInProgress = (cluster.Status.Upgrade != nil && !state.UpgradeFailed) || blueGreenInProgress(cluster.Status.BlueGreen)

	if err := gatherBackupState(ctx, reader, cluster, state); err != nil {
		return nil, err
	}

	if err := gatherReadReplicaSet(ctx, reader, cluster, state); err != nil {
		return nil, err
	}

	if err := gatherPVCState(ctx, reader, cluster, state); err != nil {
		return nil, err
	}

	gatherReadServingState(ctx, logger, reader, podObserverFactory, cluster, state)
	gatherRaftMembershipState(ctx, logger, membershipRuntime, cluster, state)
	gatherReadReplicaAutopilotHealthState(ctx, logger, membershipRuntime, cluster, state)

	// A repeated cache read cannot confirm the publication across a Pod list.
	voters, err := workload.ObserveServingVoters(ctx, cmp.Or(voterReader, reader), cluster)
	if err != nil {
		return nil, fmt.Errorf("observe serving voters for %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	state.ServingVoters = voters
	observeVoterLabels(state)
	return state, nil
}

func gatherBackupState(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) error {
	jobList := &batchv1.JobList{}
	if err := reader.List(ctx, jobList, client.InNamespace(cluster.Namespace), client.MatchingLabels{
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: constants.ComponentBackup,
	}); err != nil {
		return fmt.Errorf("failed to list backup Jobs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	selectedActiveJobName := ""
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if job.Status.Succeeded != 0 || job.Status.Failed != 0 {
			continue
		}
		if selectedActiveJobName == "" || job.Name < selectedActiveJobName {
			selectedActiveJobName = job.Name
		}
	}
	if selectedActiveJobName != "" {
		state.BackupJobName = selectedActiveJobName
		state.BackupInProgress = true
	}

	return nil
}

func gatherPVCState(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) error {
	var pvcList corev1.PersistentVolumeClaimList
	if err := reader.List(ctx, &pvcList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{constants.LabelOpenBaoCluster: cluster.Name},
	); err != nil {
		return fmt.Errorf("failed to list PVCs for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	var voters, readers claimInventory
	for i := range pvcList.Items {
		pvc := &pvcList.Items[i]
		pool, _ := portworkload.DataClaimPool(cluster, pvc.Name)
		if pool == "" || !pvc.DeletionTimestamp.IsZero() || !resourceownership.HasOwnerProof(pvc, cluster) {
			continue
		}
		if pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
			readers.observe(pvc)
			if pvc.Status.Phase == corev1.ClaimBound {
				state.ReadReplicaBoundPVCs++
			}
		} else {
			voters.observe(pvc)
		}
	}
	state.DataPVCCount = voters.count
	state.DataPVCStorageClassUnset = voters.unset
	state.DataPVCStorageClassNames = slices.Sorted(maps.Keys(voters.classes))
	state.ReadReplicaDataPVCCount = readers.count
	state.ReadReplicaDataPVCStorageClassUnset = readers.unset
	state.ReadReplicaDataPVCStorageClassNames = slices.Sorted(maps.Keys(readers.classes))
	return nil
}

type claimInventory struct {
	count   int
	unset   bool
	classes map[string]struct{}
}

func (inv *claimInventory) observe(pvc *corev1.PersistentVolumeClaim) {
	inv.count++
	name := ""
	if pvc.Spec.StorageClassName != nil {
		name = strings.TrimSpace(*pvc.Spec.StorageClassName)
	}
	if name == "" {
		inv.unset = true
		return
	}
	if inv.classes == nil {
		inv.classes = map[string]struct{}{}
	}
	inv.classes[name] = struct{}{}
}

func gatherReadReplicaSet(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) error {
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}

	readStatefulSetName := types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.ReadReplicaStatefulSetName(cluster),
	}
	readStatefulSet := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, readStatefulSetName, readStatefulSet); err != nil {
		if apierrors.IsNotFound(err) {
			state.ReadReplicaReadyReplicas = 0
			return nil
		}
		return fmt.Errorf("failed to get read StatefulSet %s/%s for status update: %w", cluster.Namespace, readStatefulSetName.Name, err)
	}

	state.ReadReplicaStatefulSet = readStatefulSet
	state.ReadReplicaReadyReplicas = readStatefulSet.Status.ReadyReplicas

	return nil
}

func observeVoterLabels(state *StatusState) {
	for i := range state.Pods {
		pod := &state.Pods[i]
		if pod.Name == state.StatefulSet.Name+"-0" {
			state.Pod0 = pod

			initialized, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelInitialized)
			if err == nil {
				state.Initialized = initialized
				state.InitializedKnown = present
			}

			sealed, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
			if err == nil {
				state.Sealed = sealed
				state.SealedKnown = present
			}
		}

		active, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if err == nil && present && active {
			state.LeaderCount++
			if state.LeaderCount == 1 {
				state.LeaderName = pod.Name
			} else {
				state.LeaderName = ""
			}
		}
	}
}

func gatherReadServingState(
	ctx context.Context,
	logger logr.Logger,
	reader client.Reader,
	podObserverFactory PodObserverFactory,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return
	}
	if state == nil || state.ReadReplicaReadyReplicas == 0 || podObserverFactory == nil {
		return
	}

	var pods corev1.PodList
	if err := reader.List(ctx, &pods,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels(resourceidentity.ReadReplicaPodSelectorLabels(cluster)),
	); err != nil {
		logger.Info("Failed to list read-replica pods for read-serving observation", "error", err)
		return
	}

	observed := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !portworkload.PodReady(pod) {
			continue
		}

		observer, err := podObserverFactory(ctx, cluster, pod.Name)
		if err != nil {
			logger.Info("Failed to create pod observer for read-replica pod", "pod", pod.Name, "error", err)
			continue
		}

		health, err := observer.Health(ctx)
		if err != nil {
			logger.Info("Failed to read pod-local health for read-replica pod", "pod", pod.Name, "error", err)
			continue
		}

		observed++
		if health != nil && health.Initialized && !health.Sealed {
			state.ReadServingAvailable = true
		}
	}

	if observed > 0 {
		state.ReadServingKnown = true
	}
}

func gatherRaftMembershipState(
	ctx context.Context,
	logger logr.Logger,
	membershipRuntime MembershipRuntime,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return
	}
	if membershipRuntime == nil || state == nil {
		return
	}

	raftConfig, err := membershipRuntime.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		logger.Info("Failed to observe Raft membership for read replicas", "error", err)
		return
	}
	if raftConfig == nil {
		return
	}

	prefix := resourceidentity.ReadReplicaStatefulSetName(cluster) + "-"
	count := int32(0)
	for _, server := range raftConfig.Config.Servers {
		if server.Voter {
			continue
		}
		if strings.HasPrefix(server.NodeID, prefix) || strings.Contains(server.Address, prefix) {
			count++
		}
	}

	state.ReadReplicaRegisteredReplicas = count
	state.ReadReplicaMembershipKnown = true
}

func gatherReadReplicaAutopilotHealthState(
	ctx context.Context,
	logger logr.Logger,
	membershipRuntime MembershipRuntime,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	if cluster == nil || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return
	}
	if membershipRuntime == nil || state == nil {
		return
	}

	autopilotState, err := membershipRuntime.ReadRaftAutopilotState(ctx, logger, cluster)
	if err != nil {
		logger.Info("Failed to observe Raft Autopilot health for read replicas", "error", err)
		return
	}
	if autopilotState == nil {
		return
	}

	prefix := resourceidentity.ReadReplicaStatefulSetName(cluster) + "-"
	count := int32(0)
	for _, server := range autopilotState.Servers {
		if strings.HasPrefix(server.ID, prefix) || strings.HasPrefix(server.Name, prefix) || strings.Contains(server.Address, prefix) {
			if server.Healthy {
				count++
			}
		}
	}

	state.ReadReplicaHealthyReplicas = count
	state.ReadReplicaAutopilotKnown = true
}
