package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (m *Manager) resetRolloutPodsForRetry(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	_, err := m.prepareRetryVoters(ctx, logger, cluster)
	return err
}

// retryPool returns all published voters. Those not listed are Ready on the
// published template.
func retryPool(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, voters ...*corev1.Pod) []client.Object {
	adoptRetryResetObjects(cluster, sts)
	listed := map[string]*corev1.Pod{}
	for _, pod := range voters {
		listed[pod.Name] = pod
	}
	pods := make([]client.Object, 0, *sts.Spec.Replicas)
	for ordinal := range *sts.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod := listed[name]
		if pod == nil {
			pod = retryPodForResetTest(sts.Namespace, name, sts.Status.UpdateRevision, sts.Spec.Template.Spec.Containers[0].Image, true)
		}
		pods = append(pods, pod)
	}
	adoptRetryResetObjects(cluster, sts, pods...)
	return pods
}

// Rendering and event tests isolate Raft IO. retry_raft_test uses the real guard.
type renderingRetryGuard struct{}

func (renderingRetryGuard) ObserveVoterUpgrade(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.VoterPublication, bool) {
	return (&workloadsvc.Manager{}).ObserveVoterUpgrade(cluster, sts)
}

func (renderingRetryGuard) CheckVoterConfig(context.Context, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet) error {
	return nil
}

func (renderingRetryGuard) CheckVoterRollout(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod, bool) error {
	return nil
}

func (renderingRetryGuard) CheckVoterRestart(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, string, bool) error {
	return nil
}

func (renderingRetryGuard) CheckVoterRetry(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod) error {
	return nil
}

func adoptRetryResetObjects(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, objects ...client.Object) {
	if cluster.Spec.Replicas < 1 {
		cluster.Spec.Replicas = 1
		if progress := cluster.Status.Upgrade; progress != nil {
			cluster.Spec.Replicas = max(cluster.Spec.Replicas, progress.CurrentPartition)
			for _, ordinal := range progress.CompletedPods {
				cluster.Spec.Replicas = max(cluster.Spec.Replicas, ordinal+1)
			}
		}
	}
	if cluster.UID == "" {
		cluster.UID = types.UID(cluster.Name + "-cluster")
	}
	if sts.UID == "" {
		sts.UID = types.UID(sts.Name + "-set")
	}
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}
	if sts.Spec.Replicas == nil {
		sts.Spec.Replicas = ptr.To(max(int32(1), cluster.Spec.Replicas))
	}
	for _, obj := range objects {
		if obj.GetUID() == "" {
			obj.SetUID(types.UID(obj.GetName() + "-uid"))
		}
		if pod, ok := obj.(*corev1.Pod); ok {
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		} else {
			obj.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))})
			annotations := obj.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			obj.SetAnnotations(annotations)
		}
	}
}
