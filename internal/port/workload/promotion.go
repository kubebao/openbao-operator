package workload

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// DeferredVoterPromotion identifies a published configuration hold at the
// running version. A later request can already specify a different version
// or image. Neither changes the identity of the published configuration.
func DeferredVoterPromotion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	marker, deferred := strings.CutPrefix(sts.Annotations[constants.AnnotationVoterRolloutTemplate], DeferredVoterTemplatePrefix)
	return deferred && heldVoterPromotion(cluster, sts, marker)
}

// SettledVoterPromotion also requires Kubernetes to observe the full hold.
// Callers must still check the live voters before accepting a strategy or
// activating a repair.
func SettledVoterPromotion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return DeferredVoterPromotion(cluster, sts) && allPromotedVotersHeld(sts)
}

// RepairableVoterPromotion permits one unavailable repair target. The
// caller checks the original Pods before staging a correction. The Raft
// disruption check still runs before each replacement.
func RepairableVoterPromotion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return DeferredVoterPromotion(cluster, sts) && observedVoterPartition(sts) &&
		*sts.Spec.Replicas > 1 && sts.Status.ReadyReplicas >= *sts.Spec.Replicas-1
}

// PromotedVoterImage returns the reference that every voter below the
// promotion partition must use. The template can already contain a digest.
func PromotedVoterImage(sts *appsv1.StatefulSet) string {
	if previous := sts.Annotations[constants.AnnotationVoterPreviousImage]; previous != "" {
		return previous
	}
	return OpenBaoContainerImage(&sts.Spec.Template.Spec)
}

// MatchesPromotedVoter checks a Pod below an observed promotion partition.
// A retry can publish a digest while the retained revision still uses the
// original tag. Require the same recorded reference on every retained Pod.
// Callers also check readiness and the complete set of voter ordinals.
func MatchesPromotedVoter(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	if pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || sts.Status.CurrentRevision == "" ||
		pod.Labels[appsv1.StatefulSetRevisionLabel] != sts.Status.CurrentRevision ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
		return false
	}
	image := PromotedVoterImage(sts)
	return image != "" && OpenBaoContainerImage(&pod.Spec) == image
}

// SingleVoterRolloutHeld identifies an ordinary template under partition
// one. The controller can publish a later edit before Kubernetes observes
// the previous one, but it cannot release the voter on that evidence alone.
func SingleVoterRolloutHeld(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return cluster.Spec.Replicas == 1 && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		heldVoterPromotion(cluster, sts, sts.Annotations[constants.AnnotationVoterRolloutTemplate]) &&
		*sts.Spec.Replicas == 1
}

// ActiveSingleVoterRollout also requires Kubernetes to observe the latest
// publication and report the original revision as current. A correction
// can replace an unready voter when the live Pod confirms that state.
func ActiveSingleVoterRollout(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return SingleVoterRolloutHeld(cluster, sts) && observedVoterPartition(sts)
}

// PromotedVotersHeld identifies a promoted pool that can still carry
// discovery settings for joining the retired cluster. A partition can
// commit before the rolling template, leaving the revisions equal.
func PromotedVotersHeld(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return isPromotedPool(cluster, sts) && retainsBlueRevision(cluster, sts) &&
		(sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType ||
			VoterPartition(sts) > 0 || HasDistinctVoterRevisions(sts))
}

// A stable pool name survives later upgrades. Older handoffs recorded
// only the name, so keep the hold when the exact revision is unknown.
func retainsBlueRevision(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	bg := cluster.Status.BlueGreen
	return bg != nil && (bg.BlueControllerRevision == "" || sts.Status.CurrentRevision == "" || sts.Status.CurrentRevision == bg.BlueControllerRevision)
}

func isPromotedPool(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return StableVoterRevision(cluster) != "" && cluster.Status.BlueGreen.Phase == api.PhaseIdle && sts.Name == StableVoterStatefulSetName(cluster)
}

func heldVoterPromotion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, fingerprint string) bool {
	if cluster.Status.Upgrade != nil || cluster.Status.CurrentVersion == "" ||
		!isPromotedPool(cluster, sts) ||
		sts.DeletionTimestamp != nil || sts.UID == "" || !resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return false
	}
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	if sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType || rolling == nil || rolling.Partition == nil ||
		sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 || *rolling.Partition != *sts.Spec.Replicas {
		return false
	}
	a := sts.Annotations
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	if image == "" || a[constants.AnnotationResolvedMainImage] != image || a[constants.AnnotationVoterTemplateVersion] != cluster.Status.CurrentVersion ||
		a[constants.AnnotationVoterTemplateRepair] != "" || a[constants.AnnotationVoterRetryHold] != "" ||
		a[constants.AnnotationVoterDigestSource] != "" || a[constants.AnnotationVoterPrefixHold] != "" {
		return false
	}
	source, err := strconv.ParseInt(a[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source > cluster.Generation {
		return false
	}
	if len(fingerprint) != sha256.Size*2 {
		return false
	}
	_, err = hex.DecodeString(fingerprint)
	return err == nil
}

func allPromotedVotersHeld(sts *appsv1.StatefulSet) bool {
	return observedVoterPartition(sts) && sts.Status.ReadyReplicas == *sts.Spec.Replicas
}

func observedVoterPartition(sts *appsv1.StatefulSet) bool {
	count := *sts.Spec.Replicas
	return HasDistinctVoterRevisions(sts) && sts.Status.ObservedGeneration >= sts.Generation && sts.Status.UpdatedReplicas == 0 &&
		sts.Status.Replicas == count && sts.Status.CurrentReplicas == count
}
