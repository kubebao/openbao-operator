package workload

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Readers can run the target image before AdminOps releases a voter. Check
// the live pool even if the withdrawal also removes it from the spec.
func (m *Manager) guardPoolsOnWithdrawal(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired *appsv1.StatefulSet,
) error {
	image := portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)
	if !template.withdrawalRequested(cluster, image) {
		return nil
	}
	// A single voter can grow before Workload restores the fingerprint.
	// Verify that every original and new voter still serves the requested image.
	if template.marker == "" && *template.sts.Spec.Replicas > 1 {
		if _, err := m.currentPodsOnImage(ctx, template.sts, image, cluster.Status.CurrentVersion, false); err != nil {
			return err
		}
	}
	reads := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	if err := m.reader.Get(ctx, key, reads); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check read workload before upgrade withdrawal: %w", err)
		}
		return m.checkMissingReadPool(ctx, cluster, template)
	}
	if reads.DeletionTimestamp != nil ||
		!resourceownership.HasManagedControllerOwnerProof(reads, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return fmt.Errorf("%w: cannot confirm read pool ownership for withdrawal", portworkload.ErrVoterTemplateRolloutPending)
	}
	return m.withdrawReaders(ctx, cluster, template, desired, reads)
}

func (m *Manager) withdrawReaders(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, desired, reads *appsv1.StatefulSet,
) error {
	held := fmt.Errorf("%w: cannot confirm that the read pool is on the original OpenBao image", portworkload.ErrVoterTemplateRolloutPending)
	requested := desired.Annotations[constants.AnnotationResolvedMainImage]
	published := reads.Annotations[constants.AnnotationResolvedMainImage]
	if requested == "" || published == "" || published != portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec) {
		return held
	}
	var pods []*corev1.Pod
	var err error
	switch {
	case reads.Spec.Replicas != nil && *reads.Spec.Replicas == 0:
		// Restore a drained pool before re-enabling readers.
		if !readPoolDrained(cluster, reads) {
			return held
		}
		if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
			return nil
		}
	case published != requested && published == template.image:
		pods, err = m.checkHeldReaders(ctx, reads, requested, cluster.Status.CurrentVersion)
	default:
		// Readers can still run a previous target. Require a matching server
		// registration on every reader before rolling that image back.
		if reads.Status.CurrentRevision != reads.Status.UpdateRevision {
			return held
		}
		pods, err = m.currentPodsOnImage(ctx, reads, published, cluster.Status.CurrentVersion, published != requested)
	}
	if err != nil || published == requested {
		return err
	}
	if err := m.restoreReaderImage(ctx, cluster, template, desired, reads, pods); err != nil {
		return err
	}
	return held
}

func hasReportedReaders(status *openbaov1alpha1.ReadReplicaStatus) bool {
	return status != nil && (status.RegisteredReplicas > 0 || status.ReadyReplicas > 0 || status.HealthyReplicas > 0)
}

// Storage can remain after every reader has drained.
func readPoolDrained(cluster *openbaov1alpha1.OpenBaoCluster, reads *appsv1.StatefulSet) bool {
	s := &reads.Status
	return !hasReportedReaders(cluster.Status.ReadReplicas) && portworkload.CurrentReplicasReady(reads) &&
		s.Replicas == 0 && s.AvailableReplicas == 0 && s.UpdatedReplicas == 0
}

// Keep one entry per ordinal, including missing readers. The optimistic
// check before the patch must cover Pods that appeared during verification.
func (m *Manager) withdrawalPods(ctx context.Context, pool *appsv1.StatefulSet, allowed func(*corev1.Pod) bool) ([]*corev1.Pod, error) {
	if pool.Spec.Replicas == nil || *pool.Spec.Replicas < 0 {
		return nil, portworkload.ErrVoterTemplateRolloutPending
	}
	var pods []*corev1.Pod
	for ordinal := range *pool.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", pool.Name, ordinal)
		pod, err := m.poolPod(ctx, pool, name)
		if err != nil {
			return nil, fmt.Errorf("check %s before upgrade withdrawal: %w", name, err)
		}
		if !allowed(pod) {
			return nil, fmt.Errorf("%w: cannot confirm the version and image of Pod %s", portworkload.ErrVoterTemplateRolloutPending, name)
		}
		pods = append(pods, pod)
	}
	return pods, nil
}

func (m *Manager) currentPodsOnImage(
	ctx context.Context, pool *appsv1.StatefulSet, image, version string, requireRegistration bool,
) ([]*corev1.Pod, error) {
	if !portworkload.CurrentReplicasReady(pool) || *pool.Spec.Replicas <= 0 || pool.Status.CurrentRevision == "" {
		return nil, portworkload.ErrVoterTemplateRolloutPending
	}
	return m.withdrawalPods(ctx, pool, func(pod *corev1.Pod) bool {
		if !portworkload.PodReady(pod) || pod.Labels[appsv1.StatefulSetRevisionLabel] != pool.Status.CurrentRevision {
			return false
		}
		actual, registered := observedPodImage(pool, pod, version)
		return actual != "" && actual == image && (!requireRegistration || registered)
	})
}

// A held target can have a missing Pod or a failed launch. A conflicting
// registration still blocks withdrawal.
func (m *Manager) checkHeldReaders(ctx context.Context, reads *appsv1.StatefulSet, original, version string) ([]*corev1.Pod, error) {
	target := reads.Annotations[constants.AnnotationResolvedMainImage]
	return m.withdrawalPods(ctx, reads, func(pod *corev1.Pod) bool {
		if pod == nil {
			return true
		}
		image, registered := observedPodImage(reads, pod, version)
		switch image {
		case "":
			return false
		case target:
			return !readerNeedsRegistration(pod) || strings.TrimSpace(pod.Labels[portopenbao.LabelVersion]) != ""
		case original:
			return true
		default:
			return registered && previousReaderRevision(reads, pod)
		}
	})
}

// A second retarget can leave a Ready, registered reader between the
// current and update revisions. Require an observed rollout that accounts
// for a Pod outside those revisions before accepting an intermediate image.
func previousReaderRevision(reads *appsv1.StatefulSet, pod *corev1.Pod) bool {
	s := &reads.Status
	revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
	if s.ObservedGeneration < reads.Generation || s.CurrentRevision == "" || s.UpdateRevision == "" ||
		revision == "" || revision == s.UpdateRevision {
		return false
	}
	if revision == s.CurrentRevision {
		return s.CurrentReplicas > 0
	}
	// During rollback the current and update counts can cover the same Pods.
	other := s.Replicas - s.UpdatedReplicas
	if s.CurrentRevision != s.UpdateRevision {
		other -= s.CurrentReplicas
	}
	return other > 0
}

func readerNeedsRegistration(pod *corev1.Pod) bool {
	if portworkload.PodReady(pod) {
		return true
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != constants.ContainerBao {
			continue
		}
		// The wrapper can fail before it starts bao. A failed launch can
		// leave the container in backoff with no version to register.
		wait, last := status.State.Waiting, status.LastTerminationState.Terminated
		if wait != nil && wait.Reason == "CrashLoopBackOff" && last != nil && last.ExitCode != 0 && !status.Ready && status.State.Running == nil {
			return false
		}
		return status.Ready || status.State.Running != nil || status.State.Terminated != nil || last != nil || status.RestartCount > 0
	}
	return false
}

// Status can lag behind a deleted StatefulSet. Only treat a requested pool
// as new if Raft contains exactly the frozen voters and no reader Pod or
// data claim remains, including resources with missing labels.
func (m *Manager) checkMissingReadPool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate) error {
	held := fmt.Errorf("%w: cannot confirm that the previous read pool has drained", portworkload.ErrVoterTemplateRolloutPending)
	status := cluster.Status.ReadReplicas
	if hasReportedReaders(status) || status != nil && status.Storage.BoundPVCs > 0 {
		return held
	}
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}
	if !template.canWithdrawVoters(cluster) || m.raftMembership == nil {
		return held
	}
	set := resourceidentity.ReadReplicaStatefulSetName(cluster)
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := m.reader.List(ctx, pods, client.InNamespace(cluster.Namespace)); err != nil {
		return fmt.Errorf("check for remaining readers: %w", err)
	}
	for i := range pods.Items {
		if _, found := resourceidentity.StatefulSetPodOrdinal(set, pods.Items[i].Name); found {
			return held
		}
	}
	claims, err := resourceownership.RetainedData(ctx, m.reader, cluster, set)
	if err != nil {
		return err
	}
	if len(claims) != 0 {
		return held
	}
	config, err := m.raftMembership.ReadRaftConfiguration(ctx, logr.FromContextOrDiscard(ctx), cluster)
	if err != nil {
		return fmt.Errorf("confirm Raft membership before adding readers: %w", err)
	}
	members, err := portopenbao.MembersByPod(cluster, config)
	count := *template.sts.Spec.Replicas
	if err != nil || len(members) != int(count) || !members.HasVoters(template.sts.Name, count) {
		return held
	}
	return nil
}
