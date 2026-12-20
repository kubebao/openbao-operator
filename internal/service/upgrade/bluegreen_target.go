package upgrade

import (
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
		// A completed promotion clears GreenImage and still needs to
		// publish its version after a later edit. A verified spelling
		// change keeps the tag until Status consumes that exact request.
		if bg.GreenImage != "" && (bg.GreenImage != cluster.Spec.Image || bg.GreenVersion != cluster.Spec.Version) {
			return ""
		}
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
		if bg.BlueRevision != "" && bg.BlueControllerRevision != "" && bg.BlueImage != resourceidentity.OpenBaoSpecImage(cluster) {
			return ""
		}
		return requested
	}
	// A rolling update can keep the pool name while changing the image.
	// Only a legacy promotion without a recorded return to BlueGreen
	// can use the exact revision as evidence of completion.
	if bg.BlueControllerRevision == "" && bg.BlueRevision != "" &&
		bg.BlueRevision == portworkload.OpenBaoClusterRevision(requested, cluster.Spec.Image, cluster.Spec.Replicas) {
		return requested
	}
	return ""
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
