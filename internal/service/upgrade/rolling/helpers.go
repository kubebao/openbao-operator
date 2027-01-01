package rolling

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// getClusterPods selects the stable voter pool.
func (m *Manager) getClusterPods(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) ([]corev1.Pod, error) {
	podList := &corev1.PodList{}
	selector := client.MatchingLabels{
		constants.LabelAppInstance:  cluster.Name,
		constants.LabelAppName:      constants.LabelValueAppNameOpenBao,
		constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
	}
	if err := m.jobReader().List(ctx, podList, client.InNamespace(cluster.Namespace), selector); err != nil {
		return nil, err
	}
	name := portworkload.StableVoterStatefulSetName(cluster)
	return slices.DeleteFunc(podList.Items, func(pod corev1.Pod) bool {
		_, ok := resourceidentity.StatefulSetPodOrdinal(name, pod.Name)
		return !ok || pod.Labels[constants.LabelOpenBaoComponent] == constants.ComponentBackup
	}), nil
}
