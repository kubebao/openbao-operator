package bluegreen

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func (m *Manager) ensureGreenReadyForBlueDemotion(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) ([]podSnapshot, error) {
	greenRevision := cluster.Status.BlueGreen.GreenRevision
	if greenRevision == "" {
		return nil, fmt.Errorf("green revision is empty in DemotingBlue phase")
	}

	greenPods, _, err := m.greenVoters(ctx, cluster)
	if err != nil {
		return nil, fmt.Errorf("failed to get Green pods: %w", err)
	}
	greenSnapshots, err := podSnapshotsFromPods(greenPods)
	if err != nil {
		return nil, err
	}

	ok, message := demotionPreconditionsSatisfied(greenSnapshots, int(upgrade.BlueGreenTargetReplicas(cluster)))
	if !ok {
		logger.Info(message)
		return nil, nil
	}

	return greenSnapshots, nil
}

func (m *Manager) waitForGreenLeaderAfterBlueDemotion(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	greenPods, _, err := m.greenVoters(ctx, cluster)
	if err != nil {
		return phaseOutcome{}, true, fmt.Errorf("failed to get Green pods after demotion: %w", err)
	}

	if len(greenPods) == 0 {
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}
	leaderPod, source, ok := m.clusterOps.FindLeaderPod(ctx, logger, cluster, greenPods)
	if !ok {
		logger.Info("Green leader not yet elected after demotion, waiting...")
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}

	logger.Info("Green leader confirmed after demotion", "pod", leaderPod, "source", source)
	return phaseOutcome{}, false, nil
}

func (m *Manager) ensureGreenReadyForBlueCleanup(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	greenRevision := cluster.Status.BlueGreen.GreenRevision
	if greenRevision == "" {
		return phaseOutcome{}, true, fmt.Errorf("green revision is empty in Cleanup phase")
	}

	greenPods, _, err := m.greenVoters(ctx, cluster)
	if err != nil {
		return phaseOutcome{}, true, fmt.Errorf("failed to get Green pods: %w", err)
	}
	greenSnapshots, err := podSnapshotsFromPods(greenPods)
	if err != nil {
		return phaseOutcome{}, true, err
	}

	leaderOK := leaderObserved(greenSnapshots)
	if !leaderOK {
		if _, source, ok := m.clusterOps.FindLeaderPod(ctx, logger, cluster, greenPods); ok {
			leaderOK = true
			logger.V(1).Info("Green leader observed via API fallback", "source", source)
		}
	}

	ok, message := cleanupPreconditionsSatisfied(greenSnapshots, int(upgrade.BlueGreenTargetReplicas(cluster)), leaderOK)
	if !ok {
		logger.Info(message)
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}

	// Earlier operators could commit Cleanup before recording the new
	// serving pool. Persist it under the reacquired reservation before
	// repairing any Service or retiring Blue.
	if cluster.Status.BlueGreen.Commitment != nil && cluster.Status.ServingVoters() == nil {
		cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: greenRevision})
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}
	if err := m.checkServingRoute(ctx, cluster); err != nil {
		if errors.Is(err, errWaitingForRoute) {
			logger.Info(err.Error())
			return requeueAfterOutcome(constants.RequeueShort), true, nil
		}
		return phaseOutcome{}, true, err
	}
	return phaseOutcome{}, false, nil
}

var errWaitingForRoute = errors.New("waiting for Services to select Green before retiring Blue")

// Publishing the serving identity does not switch an existing Service.
// Even when the latest request disables it, wait until that Service no
// longer directs clients to the pool that is about to leave Raft.
func (m *Manager) checkServingRoute(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	voters := portworkload.RecordedVoterTopology(cluster)
	if voters.ActiveRevision == "" || voters.ActiveRevision != cluster.Status.BlueGreen.GreenRevision {
		return errWaitingForRoute
	}
	selector := voters.ServiceSelector(cluster)
	if selector[constants.LabelOpenBaoRevision] != voters.ActiveRevision {
		return errWaitingForRoute
	}
	for _, route := range portworkload.RevisionServices(cluster) {
		service := &corev1.Service{}
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: route.Name}
		err := m.executionReader().Get(ctx, key, service)
		if apierrors.IsNotFound(err) {
			if route.Required {
				return errWaitingForRoute
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("read Service %s during cutover: %w", key, err)
		}
		if service.UID == "" || service.DeletionTimestamp != nil || !resourceownership.HasManagedControllerOwnerProof(service, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) || !maps.Equal(service.Spec.Selector, selector) {
			return errWaitingForRoute
		}
	}
	return nil
}

func (m *Manager) ensureBlueStatefulSetDeleted(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	status := cluster.Status.BlueGreen
	if status == nil || strings.TrimSpace(status.GreenRevision) == "" ||
		strings.TrimSpace(status.BlueRevision) == strings.TrimSpace(status.GreenRevision) {
		return phaseOutcome{}, true, fmt.Errorf("distinct Blue and Green revisions are required for Blue cleanup")
	}
	if err := resourceownership.RequireOwnerUID(cluster); err != nil {
		return phaseOutcome{}, true, fmt.Errorf("delete Blue StatefulSet: %w", err)
	}
	blueRevision := strings.TrimSpace(status.BlueRevision)
	blueStatefulSetName := portworkload.StableVoterStatefulSetName(cluster)
	if blueStatefulSetName == resourceidentity.ReadReplicaStatefulSetName(cluster) {
		return phaseOutcome{}, true, fmt.Errorf("cannot retire the read-replica workload during Blue cleanup")
	}
	blueStatefulSet := &appsv1.StatefulSet{}
	if err := m.executionReader().Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      blueStatefulSetName,
	}, blueStatefulSet); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Blue StatefulSet already deleted", "blueRevision", blueRevision)
			return phaseOutcome{}, false, nil
		}
		return phaseOutcome{}, true, fmt.Errorf("failed to get Blue StatefulSet: %w", err)
	}

	if err := verifyRetiredBlue(cluster, blueStatefulSet); err != nil {
		return phaseOutcome{}, true, err
	}
	if blueStatefulSet.DeletionTimestamp == nil {
		if status.Commitment != nil {
			if err := m.checkLiveExecution(ctx, cluster); err != nil {
				return phaseOutcome{}, true, err
			}
		}
		if err := m.checkServingRoute(ctx, cluster); err != nil {
			return phaseOutcome{}, true, err
		}
		err := m.client.Delete(ctx, blueStatefulSet, client.Preconditions{
			UID: &blueStatefulSet.UID, ResourceVersion: &blueStatefulSet.ResourceVersion,
		})
		if client.IgnoreNotFound(err) != nil {
			return phaseOutcome{}, true, fmt.Errorf("failed to delete Blue StatefulSet: %w", err)
		}
	}

	logger.Info("Waiting for Blue StatefulSet deletion", "blueRevision", blueRevision)
	return requeueAfterOutcome(constants.RequeueShort), true, nil
}

func verifyRetiredBlue(cluster *openbaov1alpha1.OpenBaoCluster, blueStatefulSet *appsv1.StatefulSet) error {
	status := cluster.Status.BlueGreen
	blueRevision := strings.TrimSpace(status.BlueRevision)
	if err := resourceownership.RequireManagedControllerOwnerProof("delete Blue StatefulSet", blueStatefulSet, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return err
	}
	if commit := status.Commitment; commit != nil && commit.BlueUID != blueStatefulSet.UID {
		return fmt.Errorf("refusing to retire a replacement Blue StatefulSet")
	}
	if blueStatefulSet.Spec.Template.Labels[constants.LabelOpenBaoRevision] != blueRevision {
		return fmt.Errorf("StatefulSet %s does not identify the retired Blue revision", blueStatefulSet.Name)
	}
	// Older status can identify the original unrevisioned workload by owner
	// provenance alone. When recorded, also require its captured controller revision.
	if blueRevision == "" && status.BlueControllerRevision != "" &&
		blueStatefulSet.Status.CurrentRevision != status.BlueControllerRevision {
		return fmt.Errorf("StatefulSet %s does not match the captured Blue controller revision", blueStatefulSet.Name)
	}
	return nil
}

func (m *Manager) ensureBluePodsTerminated(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	bluePods, err := m.getPodsByRevision(ctx, cluster, cluster.Status.BlueGreen.BlueRevision)
	if err != nil {
		return phaseOutcome{}, true, fmt.Errorf("failed to check Blue pods: %w", err)
	}

	activeBluePods := countActivePods(bluePods)
	if activeBluePods > 0 {
		logger.Info("Blue pods still exist, waiting for termination", "count", activeBluePods)
		return requeueAfterOutcome(constants.RequeueShort), true, nil
	}

	return phaseOutcome{}, false, nil
}
