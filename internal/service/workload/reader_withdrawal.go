package workload

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Check every reader before rolling the held target back. A conflicting
// registration blocks withdrawal even if the container has stopped.
func (m *Manager) checkHeldReaders(ctx context.Context, reads *appsv1.StatefulSet, original, version string) ([]*corev1.Pod, error) {
	if reads.Spec.Replicas == nil || *reads.Spec.Replicas < 0 {
		return nil, portworkload.ErrVoterTemplateRolloutPending
	}
	target := reads.Annotations[constants.AnnotationResolvedMainImage]
	pods := make([]*corev1.Pod, *reads.Spec.Replicas)
	for ordinal := range *reads.Spec.Replicas {
		pod, err := m.voterPod(ctx, reads, fmt.Sprintf("%s-%d", reads.Name, ordinal))
		if err != nil {
			return nil, fmt.Errorf("check held reader %s-%d: %w", reads.Name, ordinal, err)
		}
		pods[ordinal] = pod
		if pod == nil {
			continue
		}
		image, registered := observedPodImage(reads, pod, version)
		earlier := registered && previousReaderRevision(reads, pod)
		if image == "" || (image != target && image != original && !earlier) ||
			(image == target && readerNeedsRegistration(pod) && strings.TrimSpace(pod.Labels[portopenbao.LabelVersion]) == "") {
			return nil, fmt.Errorf("%w: cannot confirm the original server version and image on reader %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
	}
	return pods, nil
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
	if status != nil && (status.RegisteredReplicas > 0 || status.ReadyReplicas > 0 || status.HealthyReplicas > 0 || status.Storage.BoundPVCs > 0) {
		return held
	}
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) == 0 {
		return nil
	}
	if !template.canWithdrawVoters(cluster) || m.raftMembership == nil {
		return held
	}
	set := resourceidentity.ReadReplicaStatefulSetName(cluster)
	for _, resource := range []struct{ kind, prefix string }{
		{"Pod", set}, {"PersistentVolumeClaim", dataVolumeName + "-" + set},
	} {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(resource.kind + "List"))
		if err := m.reader.List(ctx, list, client.InNamespace(cluster.Namespace)); err != nil {
			return fmt.Errorf("check for remaining reader %s resources: %w", resource.kind, err)
		}
		for i := range list.Items {
			if _, found := resourceidentity.StatefulSetPodOrdinal(resource.prefix, list.Items[i].Name); found {
				return held
			}
		}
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
