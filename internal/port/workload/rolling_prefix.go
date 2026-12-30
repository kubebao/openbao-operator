package workload

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

// DeferredVoterTemplatePrefix marks a template held for a promotion or upgrade.
const DeferredVoterTemplatePrefix = "deferred:"

// VersionPrefixDiffers reports the one spelling difference that can describe
// the same server version and still select a different container tag.
func VersionPrefixDiffers(cluster *api.OpenBaoCluster) bool {
	return cluster.Status.CurrentVersion != cluster.Spec.Version && SameServerVersion(cluster)
}

// SameServerVersion covers image changes that do not change the server
// version, including a legacy digest whose original tag is unknown.
func SameServerVersion(cluster *api.OpenBaoCluster) bool {
	return cluster.Status.CurrentVersion != "" && semver.SameVersion(cluster.Status.CurrentVersion, cluster.Spec.Version)
}

// RecordVoterRetryPartition saves the release boundary in the same patch
// that switches the voters to OnDelete. A later template edit must keep it.
func RecordVoterRetryPartition(cluster *api.OpenBaoCluster, before, held *appsv1.StatefulSet) {
	strategy := before.Spec.UpdateStrategy
	if strategy.Type == appsv1.OnDeleteStatefulSetStrategyType && before.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return
	}
	delete(held.Annotations, constants.AnnotationVoterRetryPartition)
	progress := cluster.Status.Upgrade
	if progress == nil || before.Spec.Replicas == nil ||
		strategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return
	}
	rolling := strategy.RollingUpdate
	if rolling == nil || rolling.Partition == nil || *rolling.Partition < 0 || *rolling.Partition > *before.Spec.Replicas {
		return
	}
	state := "released/"
	if *rolling.Partition == *before.Spec.Replicas {
		state = "held/"
	}
	held.Annotations[constants.AnnotationVoterRetryPartition] = state + retryReleaseID(progress, before)
}

// VoterRetryStartedBeforeRelease reports whether the hold replaced a full
// partition. Older holds lost the partition, so keep their original behavior
// and skip a late snapshot. Never use another attempt's evidence.
func VoterRetryStartedBeforeRelease(progress *api.UpgradeProgress, sts *appsv1.StatefulSet) (bool, error) {
	state, recorded := sts.Annotations[constants.AnnotationVoterRetryPartition]
	if !recorded {
		return false, nil
	}
	id := retryReleaseID(progress, sts)
	switch state {
	case "held/" + id:
		return true, nil
	case "released/" + id:
		return false, nil
	default:
		return false, fmt.Errorf("voter retry partition does not match the upgrade attempt")
	}
}

func retryReleaseID(progress *api.UpgradeProgress, sts *appsv1.StatefulSet) string {
	var started int64
	if progress.StartedAt != nil {
		started = progress.StartedAt.Unix()
	}
	return fmt.Sprintf("%s/%s/%s/%d", sts.UID, progress.TargetVersion, progress.ExecutionID, started)
}

// InitialVoterVersion identifies the first published version. During
// ordered startup only the first voter may be ready. Without its report,
// require a settled set. Never infer a version from a pending revision.
func InitialVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, reported bool) string {
	if !validVoterPublication(cluster, sts) {
		return ""
	}
	if !voterTemplateSettled(sts) && (!reported || sts.Status.ObservedGeneration < sts.Generation || sts.Status.ReadyReplicas == 0 ||
		sts.Status.CurrentRevision == "" || sts.Status.CurrentRevision != sts.Status.UpdateRevision) {
		return ""
	}
	version := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	if version == "" {
		image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
		version = legacyVoterVersion(cluster.Spec.Version, image)
		if image != constants.GetOpenBaoImage(version) {
			return ""
		}
	}
	if _, err := semver.Parse(version); err != nil {
		return ""
	}
	return version
}

// SettledVoterVersion restores the spelling of an equivalent server version
// from the running voter publication. A desired template under a partition
// cannot establish the version of the voters it will replace.
func SettledVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, version string) string {
	if sts == nil || !voterTemplateSettled(sts) {
		return version
	}
	return publishedVoterVersion(cluster, sts, version)
}

func voterTemplateSettled(sts *appsv1.StatefulSet) bool {
	status := &sts.Status
	return status.ObservedGeneration >= sts.Generation && status.CurrentRevision != "" && status.CurrentRevision == status.UpdateRevision &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 && *sts.Spec.Replicas == status.Replicas && status.ReadyReplicas == status.Replicas
}

func validVoterPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.DeletionTimestamp != nil || sts.UID == "" ||
		sts.Name != StableVoterStatefulSetName(cluster) || sts.Namespace != cluster.Namespace ||
		!resourceownership.HasControllerOwnerReference(sts, cluster) {
		return false
	}
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	return image != "" && image == sts.Annotations[constants.AnnotationResolvedMainImage]
}

func publishedVoterVersion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, version string) string {
	if version == "" || !validVoterPublication(cluster, sts) {
		return version
	}
	declared := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	if declared == "" {
		return legacyVoterVersion(version, OpenBaoContainerImage(&sts.Spec.Template.Spec))
	}
	if !semver.SameVersion(declared, version) {
		return version
	}
	return declared
}

// Older controllers recorded the resolved image but not the version spelling.
// Only an exact default image can establish the other spelling. A tag on a
// custom repository or a digest does not identify the original spec.version.
func legacyVoterVersion(version, image string) string {
	other, prefixed := strings.CutPrefix(version, "v")
	if !prefixed {
		other = "v" + version
	}
	if image == constants.GetOpenBaoImage(other) {
		return other
	}
	return version
}

// PrefixCorrectionPending covers an older controller that copied the bare
// registration label into status before the user removed a leading v.
func PrefixCorrectionPending(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	current := cluster.Status.CurrentVersion
	requested := cluster.Spec.Version
	if cluster.Status.Upgrade != nil || (current != "" && current != requested) ||
		publishedVoterVersion(cluster, sts, requested) == requested {
		return false
	}
	// An ordinary rollout can replace a voter even under a full partition.
	// An unready voter can also enter OnDelete repair. Let both finish on
	// the published image before changing the tag.
	strategy := &sts.Spec.UpdateStrategy
	if sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" {
		return true
	}
	if strategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		// A divergent BlueGreen handoff retains the promoted voters.
		return !HasDistinctVoterRevisions(sts) || !RetainedBlueVoter(cluster, sts)
	}
	rolling := strategy.RollingUpdate
	if rolling == nil || rolling.Partition == nil || sts.Spec.Replicas == nil ||
		*rolling.Partition < *sts.Spec.Replicas || voterTemplateSettled(sts) {
		return true
	}
	// Keep an older hold withdrawable while its fingerprint is missing.
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	return *sts.Spec.Replicas > 1 && !strings.HasPrefix(marker, DeferredVoterTemplatePrefix) &&
		!UnmarkedVoterPrefixHold(cluster, sts)
}

// UnmarkedVoterPrefixHold recognizes the lock left by a single voter
// after growth or by a promoted pool that already held every ordinal.
// Callers still check the published version and the template itself.
func UnmarkedVoterPrefixHold(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas <= 1 || sts.Annotations[constants.AnnotationVoterRolloutTemplate] != "" || !HasDistinctVoterRevisions(sts) {
		return false
	}
	return HasVoterPrefixHold(sts) || (PromotedVotersHeld(cluster, sts) && VoterPartition(sts) >= *sts.Spec.Replicas)
}

// HasDistinctVoterRevisions reports whether Kubernetes has identified a
// template different from the one used by the current voters.
func HasDistinctVoterRevisions(sts *appsv1.StatefulSet) bool {
	s := &sts.Status
	return s.CurrentRevision != "" && s.UpdateRevision != "" && s.CurrentRevision != s.UpdateRevision
}

// OpenBaoContainerImage returns the image of the named OpenBao container.
// An absent container leaves the image unknown, even when a sidecar is present.
func OpenBaoContainerImage(spec *corev1.PodSpec) string {
	for i := range spec.Containers {
		if spec.Containers[i].Name == constants.ContainerBao {
			return spec.Containers[i].Image
		}
	}
	return ""
}

// NeedsVoterImageCheck includes legacy digest changes where only the
// published images can distinguish two spellings of the same version.
func NeedsVoterImageCheck(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return VersionPrefixDiffers(cluster) || sts.Annotations[constants.AnnotationVoterDigestSource] != ""
}

// PrefixChangesImage checks the rendered image, including a verified digest,
// before Workload publishes the new template.
func PrefixChangesImage(cluster *api.OpenBaoCluster, existing, desired *appsv1.StatefulSet) bool {
	return NeedsVoterImageCheck(cluster, desired) &&
		OpenBaoContainerImage(&existing.Spec.Template.Spec) != OpenBaoContainerImage(&desired.Spec.Template.Spec)
}

// PrefixRollout describes the voter evidence for an idle rolling cluster
// whose requested and reported versions identify the same server version.
type PrefixRollout uint8

const (
	// PrefixWaiting keeps the existing partition until Workload publishes the
	// requested generation and the voter images can be observed.
	PrefixWaiting PrefixRollout = iota
	// PrefixUnchanged permits ordinary configuration rollouts and backups.
	PrefixUnchanged
	// PrefixUpgrade leaves the partition and pre-upgrade snapshot to AdminOps.
	PrefixUpgrade
)

// RetainedBlueVoter identifies a revision held across a BlueGreen handoff.
// A later prefix edit can lock its own partition after the handoff finishes.
func RetainedBlueVoter(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return retainsBlueRevision(cluster, sts) && sts.Status.CurrentRevision != sts.Status.UpdateRevision && !HasVoterPrefixHold(sts)
}

// HasVoterPrefixHold checks that the current StatefulSet acquired the prefix lock.
func HasVoterPrefixHold(sts *appsv1.StatefulSet) bool {
	return sts.UID != "" && sts.Annotations[constants.AnnotationVoterPrefixHold] == string(sts.UID)
}

// ComparePrefixRollout checks the image of each published voter against the
// resolved template. A missing voter or a stale owner leaves the result unknown.
func ComparePrefixRollout(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, lookup func(string) (*corev1.Pod, error),
) (PrefixRollout, error) {
	voters, err := VoterReplicaCount(sts)
	if err != nil {
		return PrefixWaiting, err
	}
	// A previous controller could lock a single voter before recording progress.
	// The ordinary rollout controller only advances multi-voter partitions.
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	// A BlueGreen handoff also leaves partition one. Compare the retained
	// voter's image before assigning this partition to the rolling manager.
	// With equal version strings the hold can also be a withdrawal.
	// Compare the actual Pod in that case, even for one voter.
	if voters == 1 && VersionPrefixDiffers(cluster) && rolling != nil && rolling.Partition != nil &&
		*rolling.Partition >= voters && !RetainedBlueVoter(cluster, sts) {
		return PrefixUpgrade, nil
	}
	if OpenBaoContainerImage(&sts.Spec.Template.Spec) == "" {
		return PrefixWaiting, nil
	}
	for ordinal := int32(0); ordinal < voters; ordinal++ {
		pod, err := lookup(fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil {
			return PrefixWaiting, err
		}
		if state := CompareVoterImage(sts, pod); state != PrefixUnchanged {
			return state, nil
		}
	}
	return PrefixUnchanged, nil
}

// CompareVoterImage compares a live voter with the resolved template without
// inferring an upgrade from the partition left by an interrupted request.
func CompareVoterImage(sts *appsv1.StatefulSet, pod *corev1.Pod) PrefixRollout {
	if pod == nil || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) {
		return PrefixWaiting
	}
	published, running := OpenBaoContainerImage(&sts.Spec.Template.Spec), OpenBaoContainerImage(&pod.Spec)
	if published == "" || running == "" {
		return PrefixWaiting
	}
	if running != published {
		return PrefixUpgrade
	}
	return PrefixUnchanged
}

// CompareRetainedVoterImages compares a retained voter with the published
// and requested images. The template can already contain a superseded image.
func CompareRetainedVoterImages(sts, desired *appsv1.StatefulSet, pod *corev1.Pod) (published, requested PrefixRollout) {
	published = CompareVoterImage(sts, pod)
	switch published {
	case PrefixWaiting:
		return PrefixWaiting, PrefixWaiting
	case PrefixUpgrade:
		// Accept only a mismatch backed by the operator's image annotation
		// and a voter still running the retained revision.
		if sts.Annotations[constants.AnnotationResolvedMainImage] != OpenBaoContainerImage(&sts.Spec.Template.Spec) ||
			sts.Status.CurrentRevision == "" || pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.CurrentRevision {
			return PrefixWaiting, PrefixWaiting
		}
	}
	image := OpenBaoContainerImage(&desired.Spec.Template.Spec)
	if image == "" {
		return PrefixWaiting, PrefixWaiting
	}
	if image != OpenBaoContainerImage(&pod.Spec) {
		return published, PrefixUpgrade
	}
	return published, PrefixUnchanged
}
