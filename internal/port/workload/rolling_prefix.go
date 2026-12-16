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

func voterImage(spec *corev1.PodSpec) string {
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
	return VersionPrefixDiffers(cluster) && voterImage(&existing.Spec.Template.Spec) != voterImage(&desired.Spec.Template.Spec)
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
	if voterImage(&sts.Spec.Template.Spec) == "" {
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
	if pod == nil || pod.DeletionTimestamp != nil || !resourceownership.HasControllerOwnerReference(pod, sts) {
		return PrefixWaiting
	}
	published, running := voterImage(&sts.Spec.Template.Spec), voterImage(&pod.Spec)
	if published == "" || running == "" {
		return PrefixWaiting
	}
	if running != published {
		return PrefixUpgrade
	}
	return PrefixUnchanged
}

// CompareRetainedVoterImage checks the requested image before expanding a
// single-voter StatefulSet after a BlueGreen handoff. The published image may
// already have changed while the partition kept the voter on currentRevision.
func CompareRetainedVoterImage(sts, desired *appsv1.StatefulSet, pod *corev1.Pod) PrefixRollout {
	switch CompareVoterImage(sts, pod) {
	case PrefixWaiting:
		return PrefixWaiting
	case PrefixUpgrade:
		// Only trust a mismatch backed by the operator's image annotation
		// and a voter still running the retained revision.
		if sts.Annotations[constants.AnnotationResolvedMainImage] != voterImage(&sts.Spec.Template.Spec) ||
			sts.Status.CurrentRevision == "" || pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.CurrentRevision {
			return PrefixWaiting
		}
	}
	requested := voterImage(&desired.Spec.Template.Spec)
	if requested == "" {
		return PrefixWaiting
	}
	if requested != voterImage(&pod.Spec) {
		return PrefixUpgrade
	}
	return PrefixUnchanged
}
