package workload

import (
	"context"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// EnsureBlueGreenStatus bootstraps and repairs status.BlueGreen state used by reconcilers.
// It is safe to call repeatedly and only mutates in-memory cluster status.
func EnsureBlueGreenStatus(ctx context.Context, c client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster == nil || c == nil || portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
		return nil
	}

	bg := cluster.Status.BlueGreen
	if bg != nil && (bg.Phase != openbaov1alpha1.PhaseIdle || bg.Commitment != nil) {
		// The upgrade workflow recovers accepted executions and source counts.
		return nil
	}

	pool := cluster.Status.ServingVoters()
	if bg != nil && bg.BlueRevision != "" && bg.BlueImage != "" && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		(pool == nil || bg.BlueRevision == pool.Revision) {
		return nil
	}
	revision, image, err := resolveBluePublication(ctx, c, cluster)
	if err != nil {
		return err
	}
	if bg == nil {
		if revision == "" {
			revision = portworkload.ResolveVoterTopology(cluster).BlueRevision
		}
		bg = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
		cluster.Status.BlueGreen = bg
	}
	if pool != nil {
		bg.BlueRevision, bg.BlueControllerRevision = pool.Revision, pool.ControllerRevision
	} else if revision != "" {
		bg.BlueRevision = revision
	}
	if image != "" || strings.TrimSpace(bg.BlueImage) == "" {
		bg.BlueImage = resolveBlueImage(cluster, image)
	}
	return nil
}

func resolveBlueImage(cluster *openbaov1alpha1.OpenBaoCluster, inferredImage string) string {
	if image := strings.TrimSpace(inferredImage); image != "" {
		return image
	}

	// During upgrade, CurrentVersion tracks the active ("Blue") version.
	if cluster.Status.CurrentVersion != "" && cluster.Status.CurrentVersion != cluster.Spec.Version {
		return constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
	}

	return resourceidentity.OpenBaoSpecImage(cluster)
}
