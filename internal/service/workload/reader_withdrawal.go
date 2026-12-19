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

// ReaderWithdrawalRequested identifies a return to the original version before
// AdminOps starts an upgrade. It does not authorize a template or count change.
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
	return cluster.Spec.Version == current && published != current &&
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
	if err := m.confirmHeldVoters(ctx, cluster, voters, spec.Image); err != nil {
		return err
	}
	if reads != nil && !observedWithdrawalPool(cluster, reads, resourceidentity.ReadReplicaStatefulSetName(cluster)) {
		return fmt.Errorf("cannot confirm the reader StatefulSet owner, image or generation")
	}
	if reads == nil || *reads.Spec.Replicas == 0 {
		return confirmEmptyReadPool(cluster.Status.ReadReplicas, reads, spec.Replicas)
	}
	published := reads.Annotations[constants.AnnotationResolvedMainImage]
	// A second edit can leave the readers on an earlier target. Require
	// registration on that version before replacing an unrelated image.
	if published == spec.Image || published != voters.Annotations[constants.AnnotationResolvedMainImage] {
		if reads.Status.CurrentRevision != reads.Status.UpdateRevision {
			return fmt.Errorf("waiting for readers to converge on a single revision")
		}
		if err := m.confirmWithdrawalPods(ctx, reads, published, cluster.Status.CurrentVersion, published != spec.Image); err != nil {
			return err
		}
		if published == spec.Image {
			return nil
		}
	} else if err := m.checkHeldReaders(ctx, reads, spec.Image, cluster.Status.CurrentVersion); err != nil {
		return err
	}
	source, err := strconv.ParseInt(reads.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source >= cluster.Generation {
		return fmt.Errorf("cannot confirm the reader image predates the withdrawal")
	}
	return m.restoreReaderImage(ctx, logger, cluster, voters, reads, spec)
}

// A failed pull has no running server. Once OpenBao has started on the
// target, wait for its registration before restoring the original image.
func (m *Manager) checkHeldReaders(ctx context.Context, reads *appsv1.StatefulSet, original, version string) error {
	if reads.Spec.Replicas == nil || *reads.Spec.Replicas < 0 {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	target := reads.Annotations[constants.AnnotationResolvedMainImage]
	for ordinal := range *reads.Spec.Replicas {
		pod, err := m.voterPod(ctx, reads, ordinal)
		if err != nil {
			return fmt.Errorf("check held reader %s-%d: %w", reads.Name, ordinal, err)
		}
		if pod == nil {
			continue
		}
		image := portworkload.OpenBaoContainerImage(&pod.Spec)
		if pod.UID == "" || pod.DeletionTimestamp != nil ||
			!resourceownership.HasExactControllerOwnerReference(pod, reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			(image != target && image != original) {
			return fmt.Errorf("%w: cannot confirm owner or image of reader %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
		reported := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
		if (reported != "" || image == target && readerServerStarted(pod)) && !portopenbao.MatchesVersionLabel(reported, version) {
			return fmt.Errorf("%w: cannot confirm the original server version on reader %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
	}
	return nil
}

func readerServerStarted(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == constants.ContainerBao {
			return status.State.Running != nil || status.State.Terminated != nil || status.LastTerminationState.Terminated != nil || status.RestartCount > 0
		}
	}
	return isPodReady(pod)
}

func confirmEmptyReadPool(status *api.ReadReplicaStatus, reads *appsv1.StatefulSet, desired int32) error {
	if status != nil && (status.ReadyReplicas > 0 || status.RegisteredReplicas > 0 || status.HealthyReplicas > 0) {
		return fmt.Errorf("waiting for the last reader to leave the cluster")
	}
	if reads == nil {
		if desired > 0 || status != nil && status.Storage.BoundPVCs > 0 {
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

func (m *Manager) confirmHeldVoters(ctx context.Context, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet, image string) error {
	a := voters.Annotations
	source, err := strconv.ParseInt(a[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source >= cluster.Generation ||
		!observedWithdrawalPool(cluster, voters, portworkload.StableVoterStatefulSetName(cluster)) ||
		voters.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		voterPartition(voters) < *voters.Spec.Replicas || !portworkload.HasDistinctVoterRevisions(voters) ||
		voters.Status.UpdatedReplicas != 0 || a[constants.AnnotationVoterRetryHold] != "" ||
		a[constants.AnnotationVoterTemplateRepair] != "" || image == "" || image == a[constants.AnnotationResolvedMainImage] {
		return fmt.Errorf("cannot confirm an unreleased voter image change")
	}
	if !validWithdrawalHold(cluster, voters) {
		return fmt.Errorf("cannot confirm the voter prefix hold")
	}
	return m.confirmWithdrawalPods(ctx, voters, image, cluster.Status.CurrentVersion, false)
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

func (m *Manager) confirmWithdrawalPods(ctx context.Context, sts *appsv1.StatefulSet, image, version string, requireVersion bool) error {
	replicas := *sts.Spec.Replicas
	s := sts.Status
	if replicas < 1 || s.Replicas != replicas || s.CurrentReplicas != replicas ||
		s.ReadyReplicas != replicas || s.CurrentRevision == "" {
		return fmt.Errorf("waiting for all %s Pods on the original revision", sts.Name)
	}
	for ordinal := range replicas {
		pod, err := m.voterPod(ctx, sts, ordinal)
		if err != nil {
			return fmt.Errorf("read %s-%d before reader withdrawal: %w", sts.Name, ordinal, err)
		}
		if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || !isPodReady(pod) ||
			!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			pod.Labels[appsv1.StatefulSetRevisionLabel] != s.CurrentRevision || portworkload.OpenBaoContainerImage(&pod.Spec) != image {
			return fmt.Errorf("waiting for %s-%d with the expected owner, revision and image", sts.Name, ordinal)
		}
		registered := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
		if (registered != "" || requireVersion) && !portopenbao.MatchesVersionLabel(registered, version) {
			return fmt.Errorf("cannot confirm the registered server version on %s", pod.Name)
		}
	}
	return nil
}
