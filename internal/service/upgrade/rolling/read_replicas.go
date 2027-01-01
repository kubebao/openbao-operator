package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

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
		if pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) || !portworkload.ReadyOnPublication(sts, pod) {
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
