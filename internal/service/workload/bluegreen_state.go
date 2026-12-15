package workload

import (
	"context"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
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

	inferredRevision, inferredImage, inferErr := InferActiveRevisionFromPods(ctx, c, cluster)
	if inferErr != nil {
		logger.Error(inferErr, "Failed to infer active revision from pods; falling back to status/spec")
	}

	inferredRevision = strings.TrimSpace(inferredRevision)
	inferredImage = strings.TrimSpace(inferredImage)

	if cluster.Status.BlueGreen == nil {
		blueRevision := inferredRevision
		if blueRevision == "" {
			blueRevision = portworkload.ResolveVoterTopology(cluster).BlueRevision
		}

		cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase:        openbaov1alpha1.PhaseIdle,
			BlueRevision: blueRevision,
			BlueImage:    resolveBlueImage(cluster, inferredImage),
		}
		return
	}

	if cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseIdle {
		if cluster.Status.BlueGreen.BlueReplicas == 0 {
			name := resourceidentity.VoterStatefulSetName(cluster, cluster.Status.BlueGreen.BlueRevision)
			sts := &appsv1.StatefulSet{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, sts); err == nil && sts.Spec.Replicas != nil {
				cluster.Status.BlueGreen.BlueReplicas = *sts.Spec.Replicas
			}
		}
		return
	}
	if cluster.Status.BlueGreen.BlueRevision != "" && cluster.Status.CurrentVersion == cluster.Spec.Version {
		return
	}

	if inferredRevision != "" && inferredRevision != cluster.Status.BlueGreen.BlueRevision {
		logger.Info("Correcting BlueRevision from active pods", "from", cluster.Status.BlueGreen.BlueRevision, "to", inferredRevision)
		cluster.Status.BlueGreen.BlueRevision = inferredRevision
	}

	if inferredImage != "" && (cluster.Status.BlueGreen.BlueImage == "" || cluster.Status.BlueGreen.BlueImage != inferredImage) {
		logger.Info("Correcting BlueImage from active pods", "from", cluster.Status.BlueGreen.BlueImage, "to", inferredImage)
		cluster.Status.BlueGreen.BlueImage = inferredImage
		return
	}

	if strings.TrimSpace(cluster.Status.BlueGreen.BlueImage) == "" {
		cluster.Status.BlueGreen.BlueImage = resolveBlueImage(cluster, "")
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
