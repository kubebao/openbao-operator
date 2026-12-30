package resourceapply

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ReadVoter observes one instance of a published voter. A reused Pod name
// does not prove that the Pod belongs to this StatefulSet.
func ReadVoter(ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet, name string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod); err != nil {
		return nil, err
	}
	if pod.UID == "" || !resourceownership.IsStatefulSetPod(pod, sts) {
		return nil, fmt.Errorf("%w: voter Pod %s does not match the StatefulSet identity", portworkload.ErrVoterRolloutWaiting, name)
	}
	return pod, nil
}

// NextVoter observes the Pods of this publication. A missing Pod pauses
// an ordinary replacement. A retry only targets the original Pod UIDs.
func NextVoter(ctx context.Context, reader client.Reader, sts *appsv1.StatefulSet, activation portworkload.VoterActivation) (portworkload.VoterStep, error) {
	return activation.Next(sts, func(name string) (*corev1.Pod, error) {
		pod, err := ReadVoter(ctx, reader, sts, name)
		return pod, client.IgnoreNotFound(err)
	})
}

// ReleaseVoter commits the checked partition against the exact StatefulSet
// observed before the disruption checks. Do not retry a conflict in place.
func ReleaseVoter(ctx context.Context, writer client.Writer, sts *appsv1.StatefulSet, ordinal int32) error {
	next, err := portworkload.ReleaseVoter(sts, ordinal)
	if err != nil || next == nil {
		return err
	}
	return PatchVoterRollout(ctx, writer, sts, next)
}

// PatchVoterRollout commits a partition or its checkpoint. Any concurrent
// write invalidates the observation, even if it changed another field.
func PatchVoterRollout(ctx context.Context, writer client.Writer, before, after *appsv1.StatefulSet) error {
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	return writer.Patch(ctx, after, patch, client.FieldOwner(constants.FieldOwnerVoterRollout))
}

// DeleteVoter repairs an instance that the StatefulSet controller cannot
// replace. A Pod precondition alone cannot detect a change of publication.
func DeleteVoter(ctx context.Context, reader client.Reader, writer client.Writer, sts *appsv1.StatefulSet, pod *corev1.Pod) error {
	if pod.UID == "" || pod.ResourceVersion == "" || pod.DeletionTimestamp != nil ||
		!resourceownership.IsStatefulSetPod(pod, sts) {
		return fmt.Errorf("%w: voter repair requires the observed Pod identity", portworkload.ErrVoterRolloutWaiting)
	}
	live := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(sts), live); err != nil {
		return fmt.Errorf("%w: recheck StatefulSet: %w", portworkload.ErrVoterRolloutWaiting, err)
	}
	if live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion || live.DeletionTimestamp != nil {
		return fmt.Errorf("%w: publication changed before voter repair", portworkload.ErrVoterRolloutWaiting)
	}
	err := writer.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	// The API server can commit a deletion before the caller loses the reply.
	current := &corev1.Pod{}
	if e := reader.Get(ctx, client.ObjectKeyFromObject(pod), current); e != nil ||
		current.UID != pod.UID || current.DeletionTimestamp != nil || apierrors.IsConflict(err) {
		return fmt.Errorf("%w: recheck voter after delete: %w", portworkload.ErrVoterRolloutWaiting, err)
	}
	return err
}
