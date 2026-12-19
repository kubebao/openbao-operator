package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ReaderWithdrawalRequested identifies a possible return to the original
// version before AdminOps starts an upgrade. The live pools distinguish a
// withdrawal from a partition lock that preceded template publication.
func ReaderWithdrawalRequested(cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, image string) bool {
	if voters == nil || skipVoterRollout(cluster) || !portworkload.SameServerVersion(cluster) {
		return false
	}
	current := cluster.Status.CurrentVersion
	published := voters.Annotations[constants.AnnotationVoterTemplateVersion]
	if !semver.SameVersion(published, current) {
		return false
	}
	if source := voters.Annotations[constants.AnnotationVoterDigestSource]; source != "" {
		return image == source
	}
	// Registration can drop the leading v while the voter still runs
	// the prefixed image. Compare the request with the held publication.
	return cluster.Spec.Version != published &&
		(voters.Annotations[constants.AnnotationVoterPrefixHold] != "" ||
			strings.HasPrefix(voters.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate))
}

// GuardReaderWithdrawal restores only the reader image. A fresh pass must
// observe the recovered Pods before either pool can start another reduction.
func (m *Manager) GuardReaderWithdrawal(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	voters, reads *appsv1.StatefulSet, spec StatefulSetSpec) error {
	if err := m.confirmWithdrawalRequest(ctx, cluster, voters, spec.Image); err != nil {
		return err
	}
	if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		// A failed Pod can outlive the template rollback. Keep the existing
		// maintenance procedure available while normal reconciliation waits.
		if err := m.syncOwnedMaintenance(ctx, cluster, true); err != nil {
			return fmt.Errorf("sync maintenance during reader recovery: %w", err)
		}
	}
	original, err := m.confirmHeldVoters(ctx, cluster, voters, spec.Image)
	if err != nil {
		return err
	}
	if reads != nil && !observedWithdrawalPool(cluster, reads, resourceidentity.ReadReplicaStatefulSetName(cluster)) {
		return fmt.Errorf("cannot confirm the reader StatefulSet owner, image or generation")
	}
	if reads == nil || *reads.Spec.Replicas == 0 {
		if err := confirmEmptyReadPool(cluster.Status.ReadReplicas, reads); err != nil {
			return err
		}
		if reads == nil && spec.Replicas > 0 {
			return m.confirmNoReaders(ctx, logger, cluster, voters)
		}
		return nil
	}
	published := reads.Annotations[constants.AnnotationResolvedMainImage]
	voterImage := voters.Annotations[constants.AnnotationResolvedMainImage]
	// A retained digest source proves that the voter template was restored
	// before cleanup reached the readers. A partition lock alone can also
	// precede publication, when a different reader image is unexplained.
	restored := voterImage == original && voters.Annotations[constants.AnnotationVoterDigestSource] == original
	if published != original && voterImage == original && !restored {
		return fmt.Errorf("waiting for readers to match the restored voter publication")
	}
	var pods []*corev1.Pod
	if published == original || (published != voterImage && !restored) {
		if reads.Status.CurrentRevision != reads.Status.UpdateRevision {
			return fmt.Errorf("waiting for readers to converge on a single revision")
		}
		pods, err = m.confirmWithdrawalPods(ctx, reads, published, cluster.Status.CurrentVersion, published != original)
		if err != nil {
			return err
		}
		if published == original {
			return nil
		}
	} else {
		pods, err = m.checkHeldReaders(ctx, reads, spec.Image, cluster.Status.CurrentVersion)
		if err != nil {
			return err
		}
	}
	source, err := strconv.ParseInt(reads.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source >= cluster.Generation {
		return fmt.Errorf("cannot confirm the reader image predates the withdrawal")
	}
	return m.restoreReaderImage(ctx, logger, cluster, voters, reads, spec, pods)
}

// Check every reader before rolling the held target back. A conflicting
// registration blocks withdrawal even if the container has stopped.
func (m *Manager) checkHeldReaders(ctx context.Context, reads *appsv1.StatefulSet, original, version string) ([]*corev1.Pod, error) {
	if reads.Spec.Replicas == nil || *reads.Spec.Replicas < 0 {
		return nil, portworkload.ErrVoterTemplateRolloutPending
	}
	target := reads.Annotations[constants.AnnotationResolvedMainImage]
	pods := make([]*corev1.Pod, *reads.Spec.Replicas)
	for ordinal := range *reads.Spec.Replicas {
		pod, err := m.voterPod(ctx, reads, ordinal)
		if err != nil {
			return nil, fmt.Errorf("check held reader %s-%d: %w", reads.Name, ordinal, err)
		}
		pods[ordinal] = pod
		if pod == nil {
			continue
		}
		image := portworkload.OpenBaoContainerImage(&pod.Spec)
		reported := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
		earlier := reported != "" && isPodReady(pod) && previousReaderRevision(reads, pod)
		if pod.UID == "" || pod.DeletionTimestamp != nil ||
			!resourceownership.HasExactControllerOwnerReference(pod, reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			image == "" || (image != target && image != original && !earlier) {
			return nil, fmt.Errorf("%w: cannot confirm owner or image of reader %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
		if (reported != "" || image == target && readerNeedsRegistration(pod)) && !portopenbao.MatchesVersionLabel(reported, version) {
			return nil, fmt.Errorf("%w: cannot confirm the original server version on reader %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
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
	if isPodReady(pod) {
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

func confirmEmptyReadPool(status *api.ReadReplicaStatus, reads *appsv1.StatefulSet) error {
	if status != nil && (status.ReadyReplicas > 0 || status.RegisteredReplicas > 0 || status.HealthyReplicas > 0) {
		return fmt.Errorf("waiting for the last reader to leave the cluster")
	}
	if reads == nil {
		if status != nil && status.Storage.BoundPVCs > 0 {
			return fmt.Errorf("cannot confirm the missing read pool has drained")
		}
		return nil
	}
	s := reads.Status
	if s.Replicas != 0 || s.ReadyReplicas != 0 || s.CurrentReplicas != 0 || s.UpdatedReplicas != 0 || s.AvailableReplicas != 0 {
		return fmt.Errorf("waiting for the last reader to drain")
	}
	return nil
}

func (m *Manager) confirmWithdrawalRequest(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, image string) error {
	live := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return fmt.Errorf("confirm reader image withdrawal: %w", err)
	}
	if cluster.UID == "" || live.UID != cluster.UID || live.Generation != cluster.Generation ||
		live.Status.CurrentVersion != cluster.Status.CurrentVersion || live.Status.OperationLock != nil ||
		live.Annotations[constants.AnnotationRestoreHold] != "" || live.Status.BreakGlass != nil && live.Status.BreakGlass.Active ||
		!ReaderWithdrawalRequested(live, voters, image) {
		return fmt.Errorf("reader image withdrawal is no longer authorized")
	}
	return nil
}

func observedWithdrawalPool(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, name string) bool {
	image := sts.Annotations[constants.AnnotationResolvedMainImage]
	return sts.Name == name && sts.UID != "" && sts.ResourceVersion != "" && sts.DeletionTimestamp == nil &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas >= 0 && sts.Status.ObservedGeneration >= sts.Generation &&
		image != "" && image == portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

func (m *Manager) confirmHeldVoters(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, image string) (string, error) {
	a := voters.Annotations
	source, err := strconv.ParseInt(a[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source >= cluster.Generation ||
		!observedWithdrawalPool(cluster, voters, portworkload.StableVoterStatefulSetName(cluster)) ||
		voters.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		a[constants.AnnotationVoterRetryHold] != "" || a[constants.AnnotationVoterTemplateRepair] != "" || image == "" {
		return "", fmt.Errorf("cannot confirm an unreleased voter image change")
	}
	original, err := originalVoterImage(cluster, voters, image)
	if err != nil {
		return "", err
	}
	_, err = m.confirmWithdrawalPods(ctx, voters, original, cluster.Status.CurrentVersion, false)
	return original, err
}

// Resolve the expected image from an observed publication before checking
// the Pods. A partition lock alone does not establish which image they run.
func originalVoterImage(cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, requested string) (string, error) {
	a, s := voters.Annotations, voters.Status
	replicas := *voters.Spec.Replicas
	published := a[constants.AnnotationResolvedMainImage]
	source := a[constants.AnnotationVoterDigestSource]
	settled := s.CurrentRevision != "" && s.CurrentRevision == s.UpdateRevision && s.UpdatedReplicas == replicas
	locked := voterPartition(voters) >= replicas
	held := locked && portworkload.HasDistinctVoterRevisions(voters) && s.UpdatedReplicas == 0
	switch {
	case settled && locked && source == "" && portworkload.HasVoterPrefixHold(voters):
		// The partition patch landed before the requested template. Only
		// reduce if the voters and any readers still use the published image.
		return published, nil
	case requested == published:
		// The original digest can be back in the template while a full
		// partition still holds a configuration change on the same image.
		if source != requested || a[constants.AnnotationVoterTemplateVersion] != cluster.Spec.Version ||
			(!settled && !held) {
			return "", fmt.Errorf("waiting for the original voter publication to settle")
		}
	case !held || !validWithdrawalHold(cluster, voters):
		return "", fmt.Errorf("cannot confirm the voter prefix hold")
	}
	return requested, nil
}

func validWithdrawalHold(cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet) bool {
	marker := voters.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" && *voters.Spec.Replicas == 1 {
		// A single voter can hold the partition without a fingerprint.
		return portworkload.HasVoterPrefixHold(voters)
	}
	if voters.Annotations[constants.AnnotationVoterPrefixHold] != "" && !portworkload.HasVoterPrefixHold(voters) {
		return false
	}
	fingerprint, deferred := strings.CutPrefix(marker, deferredVoterTemplate)
	if !deferred || len(fingerprint) != sha256.Size*2 || portworkload.RetainedBlueVoter(cluster, voters) {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil
}

func (m *Manager) confirmWithdrawalPods(ctx context.Context, sts *appsv1.StatefulSet, image, version string, requireVersion bool) ([]*corev1.Pod, error) {
	replicas := *sts.Spec.Replicas
	s := sts.Status
	if replicas < 1 || s.Replicas != replicas || s.CurrentReplicas != replicas ||
		s.ReadyReplicas != replicas || s.CurrentRevision == "" {
		return nil, fmt.Errorf("waiting for all %s Pods on the original revision", sts.Name)
	}
	pods := make([]*corev1.Pod, replicas)
	for ordinal := range replicas {
		pod, err := m.voterPod(ctx, sts, ordinal)
		if err != nil {
			return nil, fmt.Errorf("read %s-%d before reader withdrawal: %w", sts.Name, ordinal, err)
		}
		if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
			!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			pod.Labels[appsv1.StatefulSetRevisionLabel] != s.CurrentRevision || portworkload.OpenBaoContainerImage(&pod.Spec) != image {
			return nil, fmt.Errorf("waiting for %s-%d with the expected owner, revision and image", sts.Name, ordinal)
		}
		pods[ordinal] = pod
		registered := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
		if (registered != "" || requireVersion) && !portopenbao.MatchesVersionLabel(registered, version) {
			return nil, fmt.Errorf("cannot confirm the registered server version on %s", pod.Name)
		}
	}
	return pods, nil
}
