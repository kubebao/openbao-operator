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

// VersionPrefixDiffers reports the one spelling difference that can describe
// the same server version and still select a different container tag.
func VersionPrefixDiffers(cluster *api.OpenBaoCluster) bool {
	current, requested := cluster.Status.CurrentVersion, cluster.Spec.Version
	return current != "" && current != requested && semver.SameVersion(current, requested)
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

// PrefixChangesImage checks the rendered image, including a verified digest,
// before Workload publishes the new template.
func PrefixChangesImage(cluster *api.OpenBaoCluster, existing, desired *appsv1.StatefulSet) bool {
	return VersionPrefixDiffers(cluster) &&
		OpenBaoContainerImage(&existing.Spec.Template.Spec) != OpenBaoContainerImage(&desired.Spec.Template.Spec)
}

// PrefixRollout describes the voter evidence for an idle rolling cluster whose
// reported and requested versions differ only by a leading v.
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

// ComparePrefixRollout checks the image of each published voter against the
// resolved template. A missing voter or a stale owner leaves the result unknown.
func ComparePrefixRollout(sts *appsv1.StatefulSet, lookup func(string) (*corev1.Pod, error)) (PrefixRollout, error) {
	voters, err := VoterReplicaCount(sts)
	if err != nil {
		return PrefixWaiting, err
	}
	// A previous controller could lock a single voter before recording progress.
	// The ordinary rollout controller only advances multi-voter partitions.
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	if voters == 1 && rolling != nil && rolling.Partition != nil && *rolling.Partition >= voters {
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
