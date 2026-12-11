package init

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func isPodReady(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}

	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}

	return false
}

// findBootstrapPod matches ordinal zero against the live voter StatefulSet.
func (m *Manager) findBootstrapPod(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*corev1.Pod, error) {
	if portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen && cluster.Status.BlueGreen == nil {
		// Infrastructure selects the stable revision before creating the first
		// voter. Do not guess its identity while that revision is unknown.
		return nil, nil
	}

	stsName := portworkload.StableVoterStatefulSetName(cluster)
	sts, err := m.clientset.AppsV1().StatefulSets(cluster.Namespace).Get(ctx, stsName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get bootstrap voter StatefulSet %s/%s: %w", cluster.Namespace, stsName, err)
	}
	if !sts.DeletionTimestamp.IsZero() ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return nil, nil
	}

	podName := portworkload.StableVoterPodName(cluster, 0)
	pod, err := m.clientset.CoreV1().Pods(cluster.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get bootstrap voter Pod %s/%s: %w", cluster.Namespace, podName, err)
	}
	// The controller reference identifies the current controller, not the
	// Pod's original creator.
	creationID := sts.Annotations[constants.AnnotationBootstrapCreationID]
	if creationID == "" ||
		sts.Spec.Template.Annotations[constants.AnnotationBootstrapCreationID] != creationID ||
		pod.Annotations[constants.AnnotationBootstrapCreationID] != creationID {
		return nil, nil
	}
	pool := pod.Labels[constants.LabelOpenBaoWorkloadPool]
	if pod.UID == "" || !pod.DeletionTimestamp.IsZero() ||
		pod.Labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator ||
		pod.Labels[constants.LabelOpenBaoCluster] != cluster.Name ||
		(pool != "" && pool != constants.LabelValueOpenBaoWorkloadPoolVoter) ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
		return nil, nil
	}
	return pod, nil
}

func logContainerNotReady(logger logr.Logger, pod *corev1.Pod) {
	if len(pod.Status.ContainerStatuses) > 0 {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == constants.ContainerBao {
				if status.Started != nil {
					logger.V(1).Info("Container running but startup probe not passed yet; waiting", "pod", pod.Name, "phase", pod.Status.Phase, "started", *status.Started)
				} else {
					logger.V(1).Info("Container running but startup probe status not available yet; waiting", "pod", pod.Name, "phase", pod.Status.Phase)
				}
			}
		}
		return
	}

	logger.V(1).Info("Container status not yet populated; waiting for Kubernetes to update pod status", "pod", pod.Name, "phase", pod.Status.Phase)
}

// isContainerRunning checks if the OpenBao container is running.
// This is used instead of isPodReady because the readiness probe may fail
// until OpenBao is initialized, creating a chicken-and-egg problem.
// If the container has a startup probe, we wait for it to pass (status.Started == true)
// to ensure the service is actually listening before attempting initialization.
// Returns false if ContainerStatuses is nil or empty (pod status not yet populated by Kubernetes).
func isContainerRunning(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}

	if len(pod.Status.ContainerStatuses) == 0 {
		return false
	}

	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == constants.ContainerBao {
			if status.State.Running == nil {
				return false
			}
			if status.Started != nil {
				return *status.Started
			}
			return false
		}
	}

	return false
}
