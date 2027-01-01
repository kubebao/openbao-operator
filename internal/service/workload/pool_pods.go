package workload

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
