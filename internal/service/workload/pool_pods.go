package workload

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (m *Manager) poolPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

// Read ordinals in order and stop at the first mismatch. A missing Pod is
// an observation that the caller can accept.
func (m *Manager) checkPoolPods(
	ctx context.Context, pool *appsv1.StatefulSet, accept func(int32, *corev1.Pod) bool,
) error {
	if pool.Spec.Replicas == nil || *pool.Spec.Replicas < 0 {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	for ordinal := range *pool.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", pool.Name, ordinal)
		pod, err := m.poolPod(ctx, pool.Namespace, name)
		if err != nil {
			return fmt.Errorf("read Pod %s: %w", name, err)
		}
		if !accept(ordinal, pod) {
			return fmt.Errorf("%w: Pod %s does not match the observed workload", portworkload.ErrVoterTemplateRolloutPending, name)
		}
	}
	return nil
}

// A missing registration cannot confirm an image change. A conflicting
// registration invalidates the observation even when the image is unchanged.
func observedPodImage(sts *appsv1.StatefulSet, pod *corev1.Pod, currentVersion string) (image string, registered bool) {
	if pod == nil {
		return "", false
	}
	version := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
	if pod.UID == "" || pod.DeletionTimestamp != nil ||
		!resourceownership.IsStatefulSetPod(pod, sts) ||
		(version != "" && !portopenbao.MatchesVersionLabel(version, currentVersion)) {
		return "", false
	}
	return portworkload.OpenBaoContainerImage(&pod.Spec), version != "" && portworkload.PodReady(pod)
}

func (m *Manager) currentPodsOnImage(
	ctx context.Context, pool *appsv1.StatefulSet, image, version string,
) error {
	if !portworkload.CurrentReplicasReady(pool) || *pool.Spec.Replicas <= 0 || portworkload.ServingRevision(pool) == "" {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	return m.checkPoolPods(ctx, pool, func(_ int32, pod *corev1.Pod) bool {
		if !portworkload.PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != portworkload.ServingRevision(pool) {
			return false
		}
		actual, _ := observedPodImage(pool, pod, version)
		return actual != "" && actual == image
	})
}
