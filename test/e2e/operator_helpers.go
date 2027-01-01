//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	controllerDeploymentName = "openbao-operator-controller"
	controllerLeaderLease    = "openbao-controller-leader.openbao.org"
)

func getControllerDeployment(ctx context.Context, c client.Reader, namespace string) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{}
	key := types.NamespacedName{Name: controllerDeploymentName, Namespace: namespace}
	if err := c.Get(ctx, key, deploy); err != nil {
		return nil, fmt.Errorf("get controller deployment %s/%s: %w", namespace, controllerDeploymentName, err)
	}
	return deploy, nil
}

func controllerForScale(ctx context.Context, c client.Reader, original *appsv1.Deployment) (*appsv1.Deployment, error) {
	d, err := getControllerDeployment(ctx, c, original.Namespace)
	if err != nil {
		return nil, err
	}
	if d.UID != original.UID || d.ResourceVersion == "" || d.Generation < 1 || d.Spec.Replicas == nil ||
		d.DeletionTimestamp != nil || d.Spec.Paused {
		return nil, fmt.Errorf("cannot scale controller Deployment %s: invalid or replaced by %s", original.UID, d.UID)
	}
	return d, nil
}

// Scale only the Deployment captured by the scenario. Cleanup can run after a
// failed request, so even a no-op must verify the live object and its Pods.
func scaleControllerDeployment(ctx context.Context, c client.Client, original *appsv1.Deployment, replicas int32) (*appsv1.Deployment, error) {
	if original == nil || original.UID == "" || original.Spec.Replicas == nil {
		return nil, fmt.Errorf("missing original controller Deployment")
	}
	d, err := controllerForScale(ctx, c, original)
	if err != nil {
		return nil, err
	}
	election, err := controllerLeaderElection(d.Spec.Template.Spec.Containers)
	if err != nil {
		return nil, err
	}
	var stopping map[string]controllerPodIdentity
	// An intentional restart must follow the exact stop. A status update
	// can change resourceVersion without changing the Deployment generation.
	if *original.Spec.Replicas == 0 && (*d.Spec.Replicas != 0 || d.Generation != original.Generation) {
		return nil, fmt.Errorf("controller Deployment %s changed during outage", d.UID)
	}
	if replicas == 0 {
		if *d.Spec.Replicas < 1 {
			return nil, fmt.Errorf("controller Deployment %s was already stopped", d.UID)
		}
		stopping, err = observeControllerPods(ctx, c, d, election)
		if err != nil {
			return nil, fmt.Errorf("identify controller Pods before stopping: %w", err)
		}
	}
	if *d.Spec.Replicas != replicas {
		before := d.DeepCopy()
		d.Spec.Replicas = ptr.To(replicas)
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := c.Patch(ctx, d, patch); err != nil {
			return nil, fmt.Errorf("scale controller to %d: %w", replicas, err)
		}
		if d.UID != original.UID || d.DeletionTimestamp != nil || d.Generation != before.Generation+1 ||
			d.Spec.Replicas == nil || *d.Spec.Replicas != replicas {
			return nil, fmt.Errorf("unexpected response scaling controller Deployment %s to %d", original.UID, replicas)
		}
	}
	if err := waitForControllerScale(ctx, c, d, election, stopping); err != nil {
		return nil, err
	}
	return d, nil
}

func waitForControllerScale(ctx context.Context, c client.Reader, d *appsv1.Deployment, election bool, stopping map[string]controllerPodIdentity) error {
	replicas := *d.Spec.Replicas
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return waitForController(ctx, func() error {
		current, err := controllerForScale(ctx, c, d)
		if err != nil {
			return err
		}
		if current.Generation != d.Generation || *current.Spec.Replicas != replicas {
			return fmt.Errorf("controller Deployment %s changed while scaling to %d", d.UID, replicas)
		}
		if current.Status.ObservedGeneration != d.Generation || !controllerRolloutComplete(current.Status, replicas) {
			return fmt.Errorf("%w: controller rollout to %d replicas, generation %d", errControllerPending, replicas, d.Generation)
		}
		pods, err := observeControllerPods(ctx, c, current, election)
		if err != nil {
			return err
		}
		if len(pods) != int(replicas) {
			return fmt.Errorf("%w: found %d controller Pods, want %d", errControllerPending, len(pods), replicas)
		}
		for name, pod := range stopping {
			if err := controllerPodGone(ctx, c, current.Namespace, name, pod.UID); err != nil {
				return err
			}
		}
		return nil
	})
}

// During a rolling update an old ready Pod and a pending replacement can
// satisfy the ready and updated counters separately.
func controllerRolloutComplete(status appsv1.DeploymentStatus, desired int32) bool {
	return status.Replicas == desired && status.ReadyReplicas == desired &&
		status.UpdatedReplicas == desired && status.AvailableReplicas == desired &&
		status.UnavailableReplicas == 0 && (status.TerminatingReplicas == nil || *status.TerminatingReplicas == 0)
}

func getControllerLeaderLease(ctx context.Context, c client.Reader, namespace string) (*coordinationv1.Lease, error) {
	lease := &coordinationv1.Lease{}
	key := types.NamespacedName{Name: controllerLeaderLease, Namespace: namespace}
	if err := c.Get(ctx, key, lease); err != nil {
		return nil, fmt.Errorf("get controller leader lease %s/%s: %w", namespace, controllerLeaderLease, err)
	}
	return lease, nil
}

// A terminating Pod can lose its selector labels before it disappears.
func controllerPodGone(ctx context.Context, c client.Reader, namespace, name string, uid types.UID) error {
	pod := &corev1.Pod{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check original controller Pod %s (%s): %w", name, uid, err)
	}
	if pod.UID == uid || pod.UID == "" {
		return fmt.Errorf("%w: original controller Pod %s (%s) has not disappeared", errControllerPending, name, uid)
	}
	return nil
}

func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Read the key projected into this Pod, even if a newer revision has been staged.
func podStartupConfig(ctx context.Context, c client.Reader, key types.NamespacedName) (string, error) {
	pod := &corev1.Pod{}
	if err := c.Get(ctx, key, pod); err != nil {
		return "", err
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name != "config" || v.ConfigMap == nil {
			continue
		}
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: v.ConfigMap.Name}, cm); err != nil {
			return "", err
		}
		if len(v.ConfigMap.Items) == 1 && v.ConfigMap.Items[0].Path == "config.hcl" {
			if source, found := cm.Data[v.ConfigMap.Items[0].Key]; found {
				return source, nil
			}
		}
	}
	return "", fmt.Errorf("cannot find the configuration selected by Pod %s", key)
}
