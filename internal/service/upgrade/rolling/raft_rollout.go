package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (m *Manager) checkRaftVoterRollout(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet,
	target *corev1.Pod,
	replacing bool,
) error {
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if replicas == 1 {
		return nil
	}
	if m.voterRolloutGuard == nil {
		return fmt.Errorf("%w: authenticated Raft voter rollout guard is unavailable", errPartitionRetry)
	}
	if err := m.voterRolloutGuard.CheckVoterRollout(ctx, logger, cluster, sts, target, replacing); err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	return nil
}

func (m *Manager) getVoterRolloutStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, int32, error) {
	sts := &appsv1.StatefulSet{}
	if err := m.jobReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts); err != nil {
		return nil, 0, fmt.Errorf("%w: observe voter rollout StatefulSet: %w", errPartitionRetry, err)
	}
	if sts.DeletionTimestamp != nil || !resourceownership.HasExactControllerOwnerReference(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, 0, fmt.Errorf("%w: cannot confirm voter StatefulSet ownership for %s", errPartitionRetry, sts.Name)
	}
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errPartitionRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.Inputs != nil && progress.Inputs.Replicas != replicas {
		return nil, 0, fmt.Errorf("%w: published voter count %d differs from accepted count %d", errPartitionRetry, replicas, progress.Inputs.Replicas)
	}
	return sts, replicas, nil
}
