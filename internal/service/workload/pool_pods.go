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

func (m *Manager) poolPod(ctx context.Context, sts *appsv1.StatefulSet, name string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := m.reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}

// Read ordinals in order and stop at the first mismatch. A missing Pod is
// an observation. A reader withdrawal can allow it and must check it again.
func (m *Manager) checkPoolPods(
	ctx context.Context, pool *appsv1.StatefulSet, accept func(int32, *corev1.Pod) bool,
) error {
	if pool.Spec.Replicas == nil || *pool.Spec.Replicas < 0 {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	for ordinal := range *pool.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", pool.Name, ordinal)
		pod, err := m.poolPod(ctx, pool, name)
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

// Keep one entry per ordinal, including missing readers. The optimistic
// check before the patch must cover Pods that appeared during verification.
func (m *Manager) readPoolPods(ctx context.Context, pool *appsv1.StatefulSet, allowed func(*corev1.Pod) bool) ([]*corev1.Pod, error) {
	var pods []*corev1.Pod
	err := m.checkPoolPods(ctx, pool, func(_ int32, pod *corev1.Pod) bool {
		pods = append(pods, pod)
		return allowed(pod)
	})
	if err != nil {
		return nil, err
	}
	return pods, nil
}

func (m *Manager) currentPodsOnImage(
	ctx context.Context, pool *appsv1.StatefulSet, image, version string, requireRegistration bool,
) ([]*corev1.Pod, error) {
	if !portworkload.CurrentReplicasReady(pool) || *pool.Spec.Replicas <= 0 || pool.Status.CurrentRevision == "" {
		return nil, portworkload.ErrVoterTemplateRolloutPending
	}
	return m.readPoolPods(ctx, pool, func(pod *corev1.Pod) bool {
		if !portworkload.PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != pool.Status.CurrentRevision {
			return false
		}
		actual, registered := observedPodImage(pool, pod, version)
		return actual != "" && actual == image && (!requireRegistration || registered)
	})
}
