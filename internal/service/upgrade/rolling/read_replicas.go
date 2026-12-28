package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (m *Manager) ensureReadReplicaPoolReadyForRollingUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (recon.Result, bool, error) {
	if !hasReadReplicas(cluster) {
		return recon.Result{}, false, nil
	}
	voters, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return recon.Result{}, false, err
	}
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if !m.executionTemplateObserved(voters, cluster) {
		return wait, true, nil
	}
	ready, err := m.readersOnPublication(ctx, logger, cluster, voters)
	if err != nil {
		return recon.Result{}, false, err
	}
	if !ready {
		return wait, true, nil
	}
	return recon.Result{}, false, nil
}

func hasReadReplicas(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster != nil && cluster.Spec.ReadReplicas != nil && cluster.Spec.ReadReplicas.Replicas > 0
}

// Both a rolling release and a retry reset can replace a voter. Check the
// readers against the resolved voter image, even for a mutable tag.
func (m *Manager) readersOnPublication(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, voters *appsv1.StatefulSet,
) (bool, error) {
	sts, err := m.getReadReplicaStatefulSet(ctx, cluster)
	if err != nil {
		return false, err
	}
	count := cluster.Spec.ReadReplicas.Replicas
	if !poolConverged(sts, count) {
		logger.Info("Waiting for read-replica StatefulSet convergence before rolling voter upgrade", "statefulSet", sts.Name, "desiredReplicas", count)
		return false, nil
	}
	target := portworkload.OpenBaoContainerImage(&voters.Spec.Template.Spec)
	if !resourceownership.HasOwnerProof(sts, cluster) || !resourceownership.HasOwnerProof(voters, cluster) ||
		voters.DeletionTimestamp != nil || target == "" || target != portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) {
		logger.Info("Waiting for read replicas on the published voter image", "statefulSet", sts.Name)
		return false, nil
	}
	pods := &corev1.PodList{}
	if err := m.jobReader().List(ctx, pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(resourceidentity.ReadReplicaPodSelectorLabels(cluster))); err != nil {
		return false, fmt.Errorf("failed to list read-replica pods: %w", err)
	}
	return m.poolHealthy(ctx, logger, cluster, sts, pods.Items)
}

func poolConverged(sts *appsv1.StatefulSet, replicas int32) bool {
	return sts.DeletionTimestamp == nil && sts.Status.ObservedGeneration >= sts.Generation &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas == replicas &&
		sts.Status.ReadyReplicas == replicas && sts.Status.UpdatedReplicas == replicas &&
		sts.Status.CurrentRevision != "" && sts.Status.CurrentRevision == sts.Status.UpdateRevision
}

func (m *Manager) poolHealthy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet, pods []corev1.Pod,
) (bool, error) {
	if len(pods) != int(*sts.Spec.Replicas) {
		logger.Info("Waiting for the expected number of Pods", "statefulSet", sts.Name, "observed", len(pods), "expected", *sts.Spec.Replicas)
		return false, nil
	}
	for i := range pods {
		pod := &pods[i]
		if pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) || !portworkload.PodReady(pod) || !portworkload.AtPublishedRevision(sts, pod) {
			logger.Info("Waiting for a Ready Pod on the published revision", "statefulSet", sts.Name, "pod", pod.Name, "revision", sts.Status.UpdateRevision)
			return false, nil
		}
		healthy, err := m.podHealthy(ctx, logger, cluster, pod.Name)
		if err != nil || !healthy {
			return false, err
		}
	}
	return true, nil
}

func (m *Manager) getReadReplicaStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	stsKey := types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      resourceidentity.ReadReplicaStatefulSetName(cluster),
	}
	if err := m.jobReader().Get(ctx, stsKey, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read-replica StatefulSet not found while preparing rolling upgrade")
		}
		return nil, fmt.Errorf("failed to get read-replica StatefulSet: %w", err)
	}
	return sts, nil
}
