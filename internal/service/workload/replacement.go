package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// RollVoters advances a published template by one step. It can pin a replacement,
// request leader step-down or delete a Pod under UID and resource version checks.
// The caller supplies the live operation check, including the reader gate.
func (m *Manager) RollVoters(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, authorize portworkload.AuthorizeVoterRollout) (portworkload.VoterRollout, error) {
	var result portworkload.VoterRollout
	if !portworkload.RepairAllowed(c) || !observedVoterRevision(sts) || sts.DeletionTimestamp != nil ||
		sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType || sts.UID == "" || sts.ResourceVersion == "" ||
		sts.Name != portworkload.StableVoterStatefulSetName(c) || !resourceownership.HasExactControllerOwnerReference(sts, c, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return result, portworkload.ErrVoterRolloutWaiting
	}
	if err := (StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}).RequireBoundPool(c, sts); err != nil {
		return result, err
	}
	target, leader, err := m.selectReplacement(ctx, logger, c, sts, &result)
	if err != nil {
		return result, err
	}
	action := voterDisruption{}
	var request portopenbao.LeaderStepDown
	if target != nil {
		action = voterDisruption{target: target.Name, targetUID: string(target.UID), replacing: true, mixed: true, expectedLeader: &leader}
		if leader {
			if m.leaders == nil {
				return result, fmt.Errorf("%w: leader step-down unavailable", portworkload.ErrVoterRolloutWaiting)
			}
			request, err = m.leaders.PrepareVoterStepDown(ctx, c, target.Name)
			if err != nil || request == nil {
				return result, fmt.Errorf("%w: recheck leadership of %s", portworkload.ErrVoterRolloutWaiting, target.Name)
			}
		}
	}
	action.pods = result.Pods
	if err := m.reconcileDisruptionReadiness(ctx, logger, c, sts, action); err != nil {
		return result, err
	}
	if leader {
		result.SteppingDown = target.Name
	}
	if err := m.confirmRollout(ctx, c, sts, result, authorize); err != nil {
		return result, err
	}
	if target == nil {
		result.Converged = portworkload.CurrentReplicasReady(sts) && len(result.Completed) == int(*sts.Spec.Replicas)
		return result, nil
	}
	live, err := resourceapply.ReadStatefulSetPod(ctx, m.reader, sts, target.Name)
	if err != nil || live.UID != target.UID || live.ResourceVersion != target.ResourceVersion || live.DeletionTimestamp != nil {
		return result, portworkload.ErrVoterRolloutWaiting
	}
	if leader {
		// Consume this observation even when the reply is lost. A new
		// election or a retry must establish a fresh pair of samples.
		next := sts.DeepCopy()
		delete(next.Annotations, constants.AnnotationVoterRolloutObservation)
		if err := resourceapply.PatchVoterRollout(ctx, m.client, sts, next); err != nil {
			return result, err
		}
		result.StepDownError = request.StepDownLeader(ctx)
		if err := result.StepDownError; err != nil {
			logger.Info("Rechecking leadership after step-down", "pod", target.Name, "error", err.Error())
		}
		return result, nil
	}
	// A timeout followed by an old read cannot prove that a delete failed.
	// Keep the exact UID selected until a replacement appears. Its readiness
	// and Raft catch-up still gate the next deletion.
	if sts.Annotations[constants.AnnotationVoterReplacement] == "" {
		return result, m.pinReplacement(ctx, sts, string(target.UID))
	}
	return result, resourceapply.DeleteVoter(ctx, m.reader, m.client, sts, target)
}

func (m *Manager) confirmRollout(ctx context.Context, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, result portworkload.VoterRollout, authorize portworkload.AuthorizeVoterRollout) error {
	if sts.Spec.Template.Annotations[configHashAnnotation] != "" {
		if err := m.CheckVoterConfig(ctx, c, sts); err != nil {
			return err
		}
	}
	if err := authorize(result.SteppingDown); err != nil {
		return err
	}
	for i := range result.Pods {
		pod := &result.Pods[i]
		current, err := resourceapply.ReadStatefulSetPod(ctx, m.reader, sts, pod.Name)
		if err != nil || current.UID != pod.UID || current.ResourceVersion != pod.ResourceVersion || current.DeletionTimestamp != nil {
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	return m.confirmPoolSnapshot(ctx, sts)
}

// Observe every ordinal before retiring a delete. A new Pod can need a
// corrected template to become Ready, even though its predecessor is gone.
func (m *Manager) reconcileReplacementPin(ctx context.Context, sts *appsv1.StatefulSet, result *portworkload.VoterRollout) error {
	pin := sts.Annotations[constants.AnnotationVoterReplacement]
	found := false
	for ordinal := range *sts.Spec.Replicas {
		pod, err := resourceapply.ReadStatefulSetPod(ctx, m.reader, sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil {
			return fmt.Errorf("%w: %w", portworkload.ErrVoterRolloutWaiting, err)
		}
		if pod.DeletionTimestamp != nil || pod.Labels[appsv1.StatefulSetRevisionLabel] == "" {
			return portworkload.ErrVoterRolloutWaiting
		}
		found = found || string(pod.UID) == pin
		result.Pods = append(result.Pods, *pod)
	}
	if pin != "" && !found {
		if err := m.pinReplacement(ctx, sts, ""); err != nil {
			return err
		}
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}

func (m *Manager) selectReplacement(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, result *portworkload.VoterRollout) (*corev1.Pod, bool, error) {
	if err := m.reconcileReplacementPin(ctx, sts, result); err != nil {
		return nil, false, err
	}
	pin := sts.Annotations[constants.AnnotationVoterReplacement]
	var stale []*corev1.Pod
	var pending, unavailable *corev1.Pod
	for ordinal := *sts.Spec.Replicas - 1; ordinal >= 0; ordinal-- {
		pod := &result.Pods[ordinal]
		if pod.Labels[appsv1.StatefulSetRevisionLabel] == sts.Status.UpdateRevision {
			if string(pod.UID) == pin || !portworkload.ReadyWithPublishedConfig(sts, pod) {
				return nil, false, portworkload.ErrVoterRolloutWaiting
			}
			result.Completed = append(result.Completed, ordinal)
			continue
		}
		if string(pod.UID) == pin {
			pending = pod
		}
		if PodReadiness(pod) != corev1.ConditionTrue {
			if unavailable != nil {
				return nil, false, portworkload.ErrVoterRolloutWaiting
			}
			unavailable = pod
		}
		stale = append(stale, pod)
	}
	if len(stale) == 0 {
		return nil, false, nil
	}
	if *sts.Spec.Replicas == 1 {
		return stale[0], false, nil
	}
	if m.raftMembership == nil {
		return nil, false, portworkload.ErrVoterRolloutWaiting
	}
	membership, err := m.raftMembership.ReadRaftConfiguration(ctx, logger, c)
	if err != nil || membership == nil {
		return nil, false, fmt.Errorf("%w: cannot determine Raft leadership", portworkload.ErrVoterRolloutWaiting)
	}
	if pending != nil {
		return pending, portopenbao.IsVoterLeader(membership, pending.Name), nil
	}
	if unavailable != nil {
		return unavailable, portopenbao.IsVoterLeader(membership, unavailable.Name), nil
	}
	for _, pod := range stale {
		if !portopenbao.IsVoterLeader(membership, pod.Name) {
			return pod, false, nil
		}
	}
	return stale[0], true, nil
}

func (m *Manager) pinReplacement(ctx context.Context, sts *appsv1.StatefulSet, uid string) error {
	next := sts.DeepCopy()
	if uid == "" {
		delete(next.Annotations, constants.AnnotationVoterReplacement)
	} else {
		metav1.SetMetaDataAnnotation(&next.ObjectMeta, constants.AnnotationVoterReplacement, uid)
	}
	return resourceapply.PatchVoterRollout(ctx, m.client, sts, next)
}

// CheckReaderConfig verifies the source selected by the accepted reader pool.
func (m *Manager) CheckReaderConfig(ctx context.Context, c *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	name := resourceidentity.ConfigMapNameForPoolWithRevision(c, constants.LabelValueOpenBaoWorkloadPoolReadReplica, "")
	_, state, err := readMountedConfig(ctx, m.reader, c, sts, name)
	if err != nil {
		return err
	}
	if state != mountVerified {
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}
