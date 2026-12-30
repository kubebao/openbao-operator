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
	"k8s.io/utils/ptr"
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
	err := m.reader.Get(ctx, key, reads)
	switch {
	case apierrors.IsNotFound(err):
		return m.checkMissingReadPool(ctx, cluster, template, key.Name)
	case err != nil:
		return fmt.Errorf("check read workload before upgrade withdrawal: %w", err)
	case reads.DeletionTimestamp != nil,
		!resourceownership.HasManagedControllerOwnerProof(reads, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")):
		return fmt.Errorf("%w: cannot confirm read pool ownership for withdrawal", portworkload.ErrVoterTemplateRolloutPending)
	default:
		return m.withdrawReaders(ctx, cluster, template, desired, reads)
	}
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
	restore := published != requested
	switch {
	case ptr.Deref(reads.Spec.Replicas, 1) == 0:
		// Restore a drained pool before re-enabling readers.
		if !readPoolDrained(cluster, reads) {
			return held
		}
		if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
			return nil
		}
	case restore && published == template.image:
		pods, err = m.checkHeldReaders(ctx, reads, requested, cluster.Status.CurrentVersion)
	case reads.Status.CurrentRevision != reads.Status.UpdateRevision:
		return held
	default:
		// Readers can still run a previous target. Require a matching server
		// registration on every reader before rolling that image back.
		pods, err = m.currentPodsOnImage(ctx, reads, published, cluster.Status.CurrentVersion, restore)
	}
	if err != nil || !restore {
		return err
	}
	if err := m.restoreReaderImage(ctx, cluster, template, desired, reads, pods); err != nil {
		return err
	}
	return held
}

// A zero-sized pool can retain storage. For a missing pool, even a
// reported claim is evidence of a previous installation.
func readPoolDrained(cluster *openbaov1alpha1.OpenBaoCluster, reads *appsv1.StatefulSet) bool {
	status := ptr.Deref(cluster.Status.ReadReplicas, openbaov1alpha1.ReadReplicaStatus{})
	if max(ptr.Deref(status.RegisteredReplicas, 0), ptr.Deref(status.ReadyReplicas, 0), ptr.Deref(status.HealthyReplicas, 0)) > 0 {
		return false
	}
	if reads == nil {
		return status.Storage.BoundPVCs <= 0
	}
	return portworkload.CurrentReplicasReady(reads) && reads.Status.AvailableReplicas == 0 && reads.Status.UpdatedReplicas == 0
}

// A held target can have a missing Pod or a failed launch. A conflicting
// registration still blocks withdrawal.
func (m *Manager) checkHeldReaders(ctx context.Context, reads *appsv1.StatefulSet, original, version string) ([]*corev1.Pod, error) {
	target := reads.Annotations[constants.AnnotationResolvedMainImage]
	return m.readPoolPods(ctx, reads, func(pod *corev1.Pod) bool {
		if pod == nil {
			return true
		}
		image, registered := observedPodImage(reads, pod, version)
		switch image {
		case "":
			return false
		case target:
			return strings.TrimSpace(pod.Labels[portopenbao.LabelVersion]) != "" || !readerNeedsRegistration(pod)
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
		running := status.Ready || status.State.Running != nil
		// The wrapper can fail before it starts bao. A failed launch can
		// leave the container in backoff with no version to register.
		wait, last := status.State.Waiting, status.LastTerminationState.Terminated
		if wait != nil && wait.Reason == "CrashLoopBackOff" && last != nil && last.ExitCode != 0 {
			return running
		}
		return running || status.State.Terminated != nil || last != nil || status.RestartCount > 0
	}
	return false
}

// Status can lag behind a deleted StatefulSet. Only treat a requested pool
// as new if Raft contains exactly the frozen voters and no reader Pod or
// data claim remains, including resources with missing labels.
func (m *Manager) checkMissingReadPool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, template voterTemplate, set string) error {
	held := fmt.Errorf("%w: cannot confirm that the previous read pool has drained", portworkload.ErrVoterTemplateRolloutPending)
	if !readPoolDrained(cluster, nil) {
		return held
	}
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}
	if !template.canWithdrawVoters(cluster) || m.raftMembership == nil {
		return held
	}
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
