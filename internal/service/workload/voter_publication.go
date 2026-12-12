package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ObserveVoterUpgrade requires a published target version and fingerprint.
// An ordinary OnDelete repair cannot supply evidence for a rolling upgrade.
func (*Manager) ObserveVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.VoterPublication, bool) {
	publication, ok := observeVoterPublication(cluster, sts)
	if !ok || sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" ||
		publication.Version != cluster.Spec.Version || len(publication.Fingerprint) != sha256.Size*2 {
		return portworkload.VoterPublication{}, false
	}
	if _, err := hex.DecodeString(publication.Fingerprint); err != nil {
		return portworkload.VoterPublication{}, false
	}
	return publication, true
}

// CheckVoterUpgradeConfig only observes the mounted configuration. Workload
// reconciliation owns recovery when the published bytes can be reproduced.
func (m *Manager) CheckVoterUpgradeConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	name := resourceidentity.ConfigMapNameWithRevision(cluster, portworkload.StableVoterRevision(cluster))
	available, err := m.publishedVoterConfigAvailable(ctx, cluster, sts, name, nil)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("waiting for ConfigMap %s to match the published voter template", name)
	}
	return nil
}

func observeVoterPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.VoterPublication, bool) {
	if cluster == nil || sts == nil || sts.DeletionTimestamp != nil || sts.UID == "" ||
		sts.Namespace != cluster.Namespace || sts.Name != portworkload.StableVoterStatefulSetName(cluster) ||
		sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 || sts.Status.ObservedGeneration < sts.Generation ||
		sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return portworkload.VoterPublication{}, false
	}
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || strings.HasPrefix(marker, deferredVoterTemplate) || sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return portworkload.VoterPublication{}, false
	}
	repair := sts.Annotations[constants.AnnotationVoterTemplateRepair]
	if repair != "" {
		if repair != marker || sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
			return portworkload.VoterPublication{}, false
		}
	} else if sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return portworkload.VoterPublication{}, false
	}
	source, err := strconv.ParseInt(sts.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	image := sts.Annotations[constants.AnnotationResolvedMainImage]
	if err != nil || source < 1 || source > cluster.Generation || image == "" || openBaoContainerImage(sts.Spec.Template.Spec.Containers) != image {
		return portworkload.VoterPublication{}, false
	}
	return portworkload.VoterPublication{
		ClusterUID: cluster.UID, StatefulSetUID: sts.UID, Generation: source, Replicas: *sts.Spec.Replicas,
		Revision: sts.Status.UpdateRevision, Fingerprint: marker, Image: image,
		Version: sts.Annotations[constants.AnnotationVoterTemplateVersion],
	}, true
}

func openBaoContainerImage(containers []corev1.Container) string {
	for _, container := range containers {
		if container.Name == constants.ContainerBao {
			return container.Image
		}
	}
	return ""
}
