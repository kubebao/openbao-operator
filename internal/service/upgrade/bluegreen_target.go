package upgrade

import (
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

// BlueGreenCompletionVersion identifies the promoted version that Status must
// publish before AdminOps can start another upgrade or change strategy.
func BlueGreenCompletionVersion(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil || EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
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
	// A leading v can select a different default tag. Only correct the
	// spelling in place when Blue already uses the requested image.
	if semver.SameVersion(current, requested) {
		image := strings.TrimSpace(cluster.Spec.Image)
		if image == "" {
			image = constants.GetOpenBaoImage(requested)
		}
		if image == bg.BlueImage || sameVerifiedBlueTag(cluster) {
			return requested
		}
	}
	// Older operators cleared GreenVersion at cleanup. Only the exact active
	// revision can establish that the current request already became Blue.
	if bg.BlueRevision != "" && bg.BlueRevision == OpenBaoClusterRevision(requested, cluster.Spec.Image, cluster.Spec.Replicas) {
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
		bg.BlueRevision != OpenBaoClusterRevision(cluster.Status.CurrentVersion, image, cluster.Spec.Replicas) {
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
