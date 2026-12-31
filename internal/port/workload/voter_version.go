package workload

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

// DeferredVoterTemplatePrefix marks a template held for a promotion or upgrade.
const DeferredVoterTemplatePrefix = "deferred:"

// ServesRequestedVersion reports whether the installed server already has the
// requested version. A leading v selects another tag but not another version.
func ServesRequestedVersion(cluster *api.OpenBaoCluster) bool {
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
		version = cluster.Spec.Version
		if OpenBaoContainerImage(&sts.Spec.Template.Spec) != constants.GetOpenBaoImage(version) {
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
	if declared == "" || !semver.SameVersion(declared, version) {
		return version
	}
	return declared
}

// HasDistinctVoterRevisions reports whether Kubernetes has identified a
// template different from the one used by the current voters.
func HasDistinctVoterRevisions(sts *appsv1.StatefulSet) bool {
	s := &sts.Status
	return s.CurrentRevision != "" && s.UpdateRevision != "" && s.CurrentRevision != s.UpdateRevision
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
func RetainedBlueVoter(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return retainsBlueRevision(cluster, sts) && sts.Status.CurrentRevision != sts.Status.UpdateRevision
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
