package upgrade

import (
	"github.com/google/go-containerregistry/pkg/name"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// BlueGreenCompletionVersion identifies the promoted version that Status must
// publish before AdminOps can start another upgrade or change strategy.
func BlueGreenCompletionVersion(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil || portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
		return ""
	}
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.Phase != openbaov1alpha1.PhaseIdle || bg.GreenRevision != "" {
		return ""
	}
	if bg.BlueRevision != "" && bg.GreenVersion != "" {
		return bg.GreenVersion
	}

	current, requested := cluster.Status.CurrentVersion, cluster.Spec.Version
	if current == "" || current == requested {
		return ""
	}
	if semver.SameVersion(current, requested) {
		// After a promoted pool returns to BlueGreen, its voters can
		// still run the original tag. A different image needs a Green
		// deployment. The original, unrevisioned pool has no promotion.
		if bg.BlueRevision != "" && bg.BlueControllerRevision != "" && bg.BlueImage != resourceidentity.OpenBaoSpecImage(cluster) &&
			!sameVerifiedBlueTag(cluster) {
			return ""
		}
		return requested
	}
	// Older operators cleared GreenVersion at cleanup. Only the exact active
	// revision can establish that the current request already became Blue.
	if bg.BlueRevision != "" && bg.BlueRevision == portworkload.OpenBaoClusterRevision(requested, cluster.Spec.Image, cluster.Spec.Replicas) {
		return requested
	}
	return ""
}

// The promoted revision records the requested tag before verification
// replaces it with a digest. A prefix edit preserves that request only if
// the original version, explicit tag and voter count reproduce the revision.
func sameVerifiedBlueTag(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	bg := cluster.Status.BlueGreen
	image := cluster.Spec.Image
	if cluster.Spec.ImageVerification == nil || !cluster.Spec.ImageVerification.Enabled || image == "" ||
		bg.BlueRevision != portworkload.OpenBaoClusterRevision(cluster.Status.CurrentVersion, image, cluster.Spec.Replicas) {
		return false
	}
	tag, err := name.NewTag(image)
	if err != nil {
		return false
	}
	pinned, err := name.NewDigest(bg.BlueImage)
	return err == nil && tag.Context().Name() == pinned.Context().Name()
}

// BlueGreenTargetReplicas returns the population selected for the active upgrade.
func BlueGreenTargetReplicas(cluster *openbaov1alpha1.OpenBaoCluster) int32 {
	if status := cluster.Status.BlueGreen; status != nil && status.Phase != openbaov1alpha1.PhaseIdle && status.GreenReplicas > 0 {
		return status.GreenReplicas
	}
	return cluster.Spec.Replicas
}

// BlueGreenSourceReplicas returns the population of the stable Blue workload.
func BlueGreenSourceReplicas(cluster *openbaov1alpha1.OpenBaoCluster) int32 {
	if status := cluster.Status.BlueGreen; status != nil && status.BlueReplicas > 0 {
		return status.BlueReplicas
	}
	return cluster.Spec.Replicas
}
