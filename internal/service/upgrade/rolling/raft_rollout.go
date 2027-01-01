package rolling

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (m *Manager) getVoterRolloutStatefulSet(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, int32, error) {
	sts := &appsv1.StatefulSet{}
	if err := m.jobReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}, sts); err != nil {
		return nil, 0, fmt.Errorf("%w: observe voter rollout StatefulSet: %w", errRolloutRetry, err)
	}
	if sts.DeletionTimestamp != nil || !resourceownership.HasExactControllerOwnerReference(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, 0, fmt.Errorf("%w: cannot confirm voter StatefulSet ownership for %s", errRolloutRetry, sts.Name)
	}
	replicas, err := portworkload.VoterReplicaCount(sts)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errRolloutRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.Inputs != nil && progress.Inputs.Replicas != replicas {
		return nil, 0, fmt.Errorf("%w: published voter count %d differs from accepted count %d", errRolloutRetry, replicas, progress.Inputs.Replicas)
	}
	return sts, replicas, nil
}
