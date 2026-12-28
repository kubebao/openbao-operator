package kube

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
