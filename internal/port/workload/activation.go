package workload

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// VoterPartition is the first ordinal Kubernetes can recreate from the new
// template. The default is zero. OnDelete has no rolling partition.
func VoterPartition(sts *appsv1.StatefulSet) int32 {
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil && rolling.Partition != nil {
		return *rolling.Partition
	}
	return 0
}

// CurrentReplicasReady reports whether Kubernetes has observed the published
// count and every Pod is ready on the serving revision.
func CurrentReplicasReady(sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.Spec.Replicas == nil || sts.Status.ObservedGeneration < sts.Generation {
		return false
	}
	n := *sts.Spec.Replicas
	return sts.Status.Replicas == n && sts.Status.ReadyReplicas == n && ServingReplicas(sts) == n
}

// PodReady reports the Ready condition. Callers must also check for deletion
// when they require a Pod to stay available.
func PodReady(pod *corev1.Pod) bool {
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

// AtPublishedRevision compares the observed revision and image with the actual
// publication. A desired tag can differ from its published digest.
func AtPublishedRevision(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	if pod == nil || pod.DeletionTimestamp != nil || sts.Status.UpdateRevision == "" ||
		pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.UpdateRevision {
		return false
	}
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	return image == "" || OpenBaoContainerImage(&pod.Spec) == image
}

// ReadyOnPublication reports whether the observed Pod runs the published
// revision and image and is Ready. Raft catch-up is checked separately.
func ReadyOnPublication(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	return PodReady(pod) && AtPublishedRevision(sts, pod)
}

// ServingReplicas uses the revision Kubernetes creates on a restart.
func ServingReplicas(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Status.UpdatedReplicas
	}
	return sts.Status.CurrentReplicas
}

// ServingRevision returns the revision used to verify a settled Pod.
func ServingRevision(sts *appsv1.StatefulSet) string {
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Status.UpdateRevision
	}
	return sts.Status.CurrentRevision
}
