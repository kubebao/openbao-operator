package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func (m *Manager) ensureSteadyReadReplicasScaledDown(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, recon.Result, error) {
	if cluster == nil || portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 ||
		core.CurrentBlueGreenPhase(cluster.Status.BlueGreen) == openbaov1alpha1.PhaseRestoringReadReplicas {
		return false, recon.Result{}, nil
	}

	readStatefulSet := &appsv1.StatefulSet{}
	key := client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.ReadReplicaStatefulSetName(cluster),
	}
	if err := m.executionReader().Get(ctx, key, readStatefulSet); err != nil {
		if apierrors.IsNotFound(err) {
			return false, recon.Result{}, nil
		}
		return true, recon.Result{}, fmt.Errorf("failed to get steady read-replica StatefulSet %s/%s: %w", key.Namespace, key.Name, err)
	}

	if readReplicaStatefulSetScaledDown(readStatefulSet) {
		return false, recon.Result{}, nil
	}

	logger.Info(
		"Waiting for steady read replicas to scale down before blue/green continues",
		"statefulSet", readStatefulSet.Name,
		"specReplicas", ptr.Deref(readStatefulSet.Spec.Replicas, 0),
		"statusReplicas", readStatefulSet.Status.Replicas,
		"readyReplicas", readStatefulSet.Status.ReadyReplicas,
		"currentReplicas", readStatefulSet.Status.CurrentReplicas,
	)
	return true, requeueShort(), nil
}

func readReplicaStatefulSetScaledDown(sts *appsv1.StatefulSet) bool {
	if sts == nil {
		return true
	}
	if sts.Status.ObservedGeneration < sts.Generation {
		return false
	}
	if ptr.Deref(sts.Spec.Replicas, 0) != 0 {
		return false
	}
	return sts.Status.Replicas == 0 && sts.Status.ReadyReplicas == 0 && sts.Status.CurrentReplicas == 0
}
