package workload

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// VoterPartition is the first ordinal Kubernetes can recreate from the new
// template. The default is zero. OnDelete has no rolling partition.
func VoterPartition(sts *appsv1.StatefulSet) int32 {
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil && rolling.Partition != nil {
		return *rolling.Partition
	}
	return 0
}

// WithPartition changes only the rolling boundary. Preserve other strategy
// settings, including maxUnavailable. The caller owns the transition from
// OnDelete during a repair or promotion.
func WithPartition(sts *appsv1.StatefulSet, partition int32) *appsv1.StatefulSet {
	updated := sts.DeepCopy()
	updated.Spec.UpdateStrategy = PartitionedStrategy(sts, partition)
	return updated
}

// PartitionedStrategy sets the same rolling policy for a freeze and a release.
func PartitionedStrategy(sts *appsv1.StatefulSet, partition int32) appsv1.StatefulSetUpdateStrategy {
	rolling := sts.Spec.UpdateStrategy.RollingUpdate.DeepCopy()
	if rolling == nil {
		rolling = &appsv1.RollingUpdateStatefulSetStrategy{}
	}
	rolling.Partition = &partition
	return appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: rolling}
}

// ReleaseVoter prepares the guarded write after the caller has checked the
// publication, higher ordinals and Raft health. A stale checkpoint can trail
// an already committed release. Never raise the partition to match it.
func ReleaseVoter(sts *appsv1.StatefulSet, ordinal int32) (*appsv1.StatefulSet, error) {
	replicas, err := VoterReplicaCount(sts)
	if err != nil {
		return nil, err
	}
	if ordinal < 0 || ordinal >= replicas || sts.DeletionTimestamp != nil ||
		sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		sts.Status.ObservedGeneration < sts.Generation {
		return nil, fmt.Errorf("%w: cannot release ordinal %d on StatefulSet %s", ErrVoterRolloutWaiting, ordinal, sts.Name)
	}
	if VoterPartition(sts) <= ordinal {
		return nil, nil
	}
	next := WithPartition(sts, ordinal)
	if ordinal == 0 {
		delete(next.Annotations, constants.AnnotationVoterPrefixHold)
		delete(next.Annotations, constants.AnnotationVoterPreviousImage)
	}
	return next, nil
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

// VoterAction is the next operation for one observed ordinal. A release
// belongs to the StatefulSet controller until a new Pod is ready.
type VoterAction uint8

const (
	WaitForVoter VoterAction = iota
	ReplaceVoter
	ConfirmVoter
	RepairReleasedVoter
)

// AssessVoter uses the live partition, including when a status write was
// interrupted. A replacement needs a separate disruption check. Only a
// rolling upgrade can authorize repair of a released, stale image.
func AssessVoter(sts *appsv1.StatefulSet, pod *corev1.Pod, ordinal int32) VoterAction {
	if pod == nil || pod.DeletionTimestamp != nil || sts.DeletionTimestamp != nil ||
		sts.Status.UpdateRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
		return WaitForVoter
	}
	if AtPublishedRevision(sts, pod) {
		if PodReady(pod) {
			return ConfirmVoter
		}
		return WaitForVoter
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType || ordinal < VoterPartition(sts) {
		return ReplaceVoter
	}
	// A stale image can block OrderedReady indefinitely after a failed
	// upgrade. Let Kubernetes finish normal replacements on its own.
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	if image != "" && OpenBaoContainerImage(&pod.Spec) != image &&
		(!PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision) {
		return RepairReleasedVoter
	}
	return WaitForVoter
}
