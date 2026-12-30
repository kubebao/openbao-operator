package workload

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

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

// CurrentReplicasReady reports whether Kubernetes has observed the published
// count and all those Pods are ready on currentRevision. An update revision
// can still be waiting behind a partition.
func CurrentReplicasReady(sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.Spec.Replicas == nil || sts.Status.ObservedGeneration < sts.Generation {
		return false
	}
	n := *sts.Spec.Replicas
	return sts.Status.Replicas == n && sts.Status.ReadyReplicas == n && sts.Status.CurrentReplicas == n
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

// VoterAction describes the next check or change to the published pool.
type VoterAction uint8

const (
	WaitForVoter VoterAction = iota
	ReleaseVoterPartition
	RepairVoter
	ConfirmVoter
	VerifyVoters
)

// VoterStep binds a decision to the Pod read for this pass. The caller
// must check disruption safety and operation ownership before acting.
type VoterStep struct {
	Action  VoterAction
	Ordinal int32
	Pod     *corev1.Pod
	// A Pod can already be current below the live partition.
	NeedsRelease bool
}

// VoterActivation selects an ordinary rollout by default. An upgrade
// confirms progress one voter at a time. A retry can repair only the
// original Pod UIDs recorded before the first deletion.
type VoterActivation struct {
	UpgradePartition *int32
	RetryUID         func(name string) types.UID
}

// Next scans the published pool in descending order. Read must verify
// the Pod's identity and ownership against this StatefulSet.
func (a VoterActivation) Next(sts *appsv1.StatefulSet, read func(string) (*corev1.Pod, error)) (VoterStep, error) {
	replicas, err := VoterReplicaCount(sts)
	if err != nil {
		return VoterStep{}, err
	}
	if !a.validPartition(sts, replicas) {
		return VoterStep{}, fmt.Errorf("%w: invalid partition for voter activation on %s", ErrVoterRolloutWaiting, sts.Name)
	}
	if sts.DeletionTimestamp != nil || sts.Status.UpdateRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
		return VoterStep{}, nil
	}
	partition := VoterPartition(sts)
	next := VoterStep{Action: VerifyVoters, NeedsRelease: partition > 0}
	for ordinal := replicas - 1; ordinal >= 0; ordinal-- {
		name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
		pod, err := read(name)
		if err != nil {
			return VoterStep{}, err
		}
		if a.RetryUID != nil && (pod == nil || pod.UID != a.RetryUID(name)) {
			continue
		}
		step := VoterStep{Ordinal: ordinal, Pod: pod, NeedsRelease: ordinal < partition}
		step.Action = a.assess(sts, step)
		if step.Action == ConfirmVoter && !a.pendingConfirmation(ordinal) {
			continue
		}
		if !step.deferRepair(sts) {
			return step, nil
		}
		// During a protected correction, an unavailable original takes
		// priority over a healthy voter that would otherwise be next.
		if next.Pod == nil {
			next = step
		}
	}
	return next, nil
}

func (a VoterActivation) pendingConfirmation(ordinal int32) bool {
	return a.UpgradePartition != nil && ordinal < *a.UpgradePartition
}

func (a VoterActivation) validPartition(sts *appsv1.StatefulSet, replicas int32) bool {
	if VoterPartition(sts) < 0 {
		return false
	}
	if a.UpgradePartition != nil {
		return a.RetryUID == nil && *a.UpgradePartition >= 0 && *a.UpgradePartition <= replicas &&
			sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType
	}
	return a.RetryUID == nil || replicas == 1 || sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType
}

func (s VoterStep) deferRepair(sts *appsv1.StatefulSet) bool {
	return s.Action == RepairVoter && PodReady(s.Pod) && sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType
}

func (a VoterActivation) assess(sts *appsv1.StatefulSet, step VoterStep) VoterAction {
	pod := step.Pod
	if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil {
		return WaitForVoter
	}
	published := AtPublishedRevision(sts, pod)
	if published && PodReady(pod) {
		return ConfirmVoter
	}
	// A checkpoint cannot authorize a different replacement or bypass a
	// previously confirmed voter that is no longer on the publication.
	if a.UpgradePartition != nil && !a.pendingConfirmation(step.Ordinal) {
		return WaitForVoter
	}
	if a.RetryUID != nil {
		if step.NeedsRelease {
			return WaitForVoter
		}
		return RepairVoter
	}
	if published {
		return WaitForVoter
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return RepairVoter
	}
	if step.NeedsRelease {
		return ReleaseVoterPartition
	}
	if a.UpgradePartition != nil && stalledVoterImage(sts, pod) {
		return RepairVoter
	}
	return WaitForVoter
}

func stalledVoterImage(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	// A stale image can block OrderedReady indefinitely after a failed
	// upgrade. Let Kubernetes finish normal replacements on its own.
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	return image != "" && OpenBaoContainerImage(&pod.Spec) != image &&
		(!PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision)
}
