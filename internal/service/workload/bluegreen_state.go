package workload

import (
	"context"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// EnsureBlueGreenStatus bootstraps and repairs status.BlueGreen state used by reconcilers.
// It is safe to call repeatedly and only mutates in-memory cluster status.
func EnsureBlueGreenStatus(ctx context.Context, logger logr.Logger, c client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster == nil || c == nil || portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyBlueGreen {
		return
	}

	bg := cluster.Status.BlueGreen
	if bg != nil && bg.Phase != openbaov1alpha1.PhaseIdle {
		if bg.BlueReplicas == 0 {
			var set appsv1.StatefulSet
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.VoterStatefulSetName(cluster, bg.BlueRevision)}
			if err := c.Get(ctx, key, &set); err == nil && set.Spec.Replicas != nil && ownedServingSet(cluster, &set) != nil {
				bg.BlueReplicas = *set.Spec.Replicas
			}
		}
		return
	}

	pool := cluster.Status.ServingVoters()
	if bg != nil && bg.BlueRevision != "" && cluster.Status.CurrentVersion == cluster.Spec.Version &&
		(pool == nil || bg.BlueRevision == pool.Revision) {
		return
	}
	revision, image, err := InferActiveRevisionFromPods(ctx, c, cluster)
	if err != nil {
		logger.Error(err, "Failed to read the serving voter publication")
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
