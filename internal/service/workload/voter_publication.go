package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// voterTemplate describes one StatefulSet snapshot. Its markers can be
// incomplete. Use publication to validate them and read again after a write.
type voterTemplate struct {
	sts                        *appsv1.StatefulSet
	partition                  *int32
	marker, fingerprint        string
	deferred                   bool
	repair, retry              string
	generation, version, image string
}

func readVoterTemplate(sts *appsv1.StatefulSet) voterTemplate {
	a := sts.Annotations
	marker := a[constants.AnnotationVoterRolloutTemplate]
	fingerprint, deferred := strings.CutPrefix(marker, deferredVoterTemplate)
	template := voterTemplate{
		sts: sts, marker: marker, fingerprint: fingerprint, deferred: deferred,
		repair:     a[constants.AnnotationVoterTemplateRepair],
		retry:      a[constants.AnnotationVoterRetryHold],
		generation: a[constants.AnnotationClusterGeneration],
		version:    a[constants.AnnotationVoterTemplateVersion],
		image:      a[constants.AnnotationResolvedMainImage],
	}
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil {
		template.partition = rolling.Partition
	}
	return template
}

func (v voterTemplate) publishedUpgrade(cluster *api.OpenBaoCluster) bool {
	if v.deferred {
		return cluster.Status.Upgrade == nil && v.heldPrefixImage(cluster) && v.version == cluster.Spec.Version && v.currentGeneration(cluster)
	}
	return pendingVersionUpgrade(cluster) && v.currentGeneration(cluster)
}

// A held prefix edit has the same semantic version as the running voters.
// Use the stored version so a later request cannot change who owns the hold.
func (v voterTemplate) heldPrefixImage(cluster *api.OpenBaoCluster) bool {
	// A single voter can grow under its UID-bound hold before Workload
	// has restored the fingerprint for the multi-voter publication.
	expanded := v.marker == "" && portworkload.HasVoterPrefixHold(v.sts) &&
		v.sts.Spec.Replicas != nil && *v.sts.Spec.Replicas > 1 && v.hasDistinctRevisions()
	return (v.deferred || expanded) && v.prefixTarget(cluster)
}

// A single voter can publish a prefix change without a rollout fingerprint.
// The initial partition patch sets the hold before the template changes.
// A converged revision at that point still describes the original image.
// Keep guarding the readers while observation of a newer template is pending.
func (v voterTemplate) singleVoterPrefixHold(cluster *api.OpenBaoCluster) bool {
	return v.marker == "" && v.sts.Spec.Replicas != nil && *v.sts.Spec.Replicas == 1 &&
		portworkload.HasVoterPrefixHold(v.sts) && v.prefixTarget(cluster) && !VoterRevisionsConverged(cluster, v.sts)
}

func (v voterTemplate) prefixTarget(cluster *api.OpenBaoCluster) bool {
	current := cluster.Status.CurrentVersion
	// During withdrawal a running voter can report the bare version of
	// its prefixed tag. The UID-bound hold still identifies the edit.
	return current != "" && semver.SameVersion(v.version, current) &&
		(v.version != current || v.sts.Annotations[constants.AnnotationVoterDigestSource] != "" ||
			portworkload.HasVoterPrefixHold(v.sts) && portworkload.VersionPrefixDiffers(cluster))
}

func (v voterTemplate) currentGeneration(cluster *api.OpenBaoCluster) bool {
	return v.generation == strconv.FormatInt(cluster.Generation, 10)
}

func (v voterTemplate) sourceGeneration(cluster *api.OpenBaoCluster) (int64, bool) {
	source, err := strconv.ParseInt(v.generation, 10, 64)
	return source, err == nil && source > 0 && source <= cluster.Generation
}

// Blue can recover a pin from the active StatefulSet. Carry its tag only
// across a continuous request. An intervening generation could have
// replaced the tag, even when the pinned digest has not changed.
func (v voterTemplate) retainsSource(cluster *api.OpenBaoCluster, image string) bool {
	generation, ok := v.sourceGeneration(cluster)
	if !ok || cluster.Generation-generation > 1 {
		return false
	}
	return v.image == image && v.version == cluster.Spec.Version && v.matchesRequestedImage(cluster)
}

// A later edit can invalidate the generation without changing the owner of
// the published version rollout. Only AdminOps can release those voters.
func (v voterTemplate) changesVersion(cluster *api.OpenBaoCluster) bool {
	current := cluster.Status.CurrentVersion
	return v.version != "" && current != "" && (v.heldPrefixImage(cluster) || !semver.SameVersion(v.version, current))
}

func (v voterTemplate) hasDistinctRevisions() bool {
	return portworkload.HasDistinctVoterRevisions(v.sts)
}

func (v voterTemplate) awaitingRepairTemplate() bool {
	return v.repair != "" &&
		(v.repair != v.marker || v.sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType)
}

func (v voterTemplate) ordinalReleased(ordinal int32) bool {
	return v.partition != nil && ordinal >= *v.partition
}

func (v voterTemplate) partitionFrozen() bool {
	sts := v.sts
	return v.retry == "" && sts.Spec.Replicas != nil &&
		sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType &&
		v.partition != nil && *v.partition >= *sts.Spec.Replicas &&
		sts.Status.ObservedGeneration >= sts.Generation && sts.Status.Replicas == *sts.Spec.Replicas &&
		sts.Status.UpdatedReplicas == 0
}

func (v voterTemplate) frozenAtCurrentRevision() bool {
	return v.partitionFrozen() && allReplicasCurrentAndReady(v.sts)
}

func allReplicasCurrentAndReady(sts *appsv1.StatefulSet) bool {
	return sts.Status.ReadyReplicas == *sts.Spec.Replicas && sts.Status.CurrentReplicas == *sts.Spec.Replicas
}

// A filesystem restart can retain currentRevision under a full partition.
// A rolling upgrade must still be waiting for its prerequisites.
func (v voterTemplate) retainsCurrentRevision(cluster *api.OpenBaoCluster) bool {
	if v.repair != "" || !v.hasDistinctRevisions() || !v.frozenAtCurrentRevision() {
		return false
	}
	if v.deferred {
		return v.fingerprint != ""
	}
	_, observed := v.upgradePublication(cluster)
	return observed && pendingVersionUpgrade(cluster)
}

// ObserveVoterUpgrade requires a published target version and fingerprint.
// An ordinary OnDelete repair cannot supply evidence for a rolling upgrade.
func (*Manager) ObserveVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.VoterPublication, bool) {
	if cluster == nil || sts == nil {
		return portworkload.VoterPublication{}, false
	}
	return readVoterTemplate(sts).upgradePublication(cluster)
}

func (v voterTemplate) upgradePublication(cluster *api.OpenBaoCluster) (portworkload.VoterPublication, bool) {
	if v.version != cluster.Spec.Version {
		return portworkload.VoterPublication{}, false
	}
	return v.versionPublication(cluster)
}

// Bind the upgrade to the published fingerprint. Only a held prefix image can
// supply a deferred fingerprint. Ordinary rollouts still reject all holds.
func (v voterTemplate) versionPublication(cluster *api.OpenBaoCluster) (portworkload.VoterPublication, bool) {
	if v.repair != "" || (v.deferred && !v.heldPrefixImage(cluster)) || len(v.fingerprint) != sha256.Size*2 {
		return portworkload.VoterPublication{}, false
	}
	if _, err := hex.DecodeString(v.fingerprint); err != nil {
		return portworkload.VoterPublication{}, false
	}
	return v.publication(cluster)
}

// CheckVoterConfig only observes the mounted configuration. Workload
// reconciliation owns recovery when the published bytes can be reproduced.
func (m *Manager) CheckVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	name := resourceidentity.ConfigMapNameWithRevision(cluster, portworkload.StableVoterRevision(cluster))
	_, available, err := m.readPublishedVoterConfig(ctx, cluster, sts, name, nil)
	if err != nil {
		return err
	}
	if !available {
		return fmt.Errorf("waiting for ConfigMap %s to match the published voter template", name)
	}
	return nil
}

func (v voterTemplate) publication(cluster *api.OpenBaoCluster) (portworkload.VoterPublication, bool) {
	if v.fingerprint == "" || v.retry != "" || v.awaitingRepairTemplate() ||
		(v.repair == "" && v.sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType) {
		return portworkload.VoterPublication{}, false
	}
	source, ok := v.observedSourceGeneration(cluster)
	if !ok {
		return portworkload.VoterPublication{}, false
	}
	return portworkload.VoterPublication{
		ClusterUID: cluster.UID, StatefulSetUID: v.sts.UID, Generation: source, Replicas: *v.sts.Spec.Replicas,
		Revision: v.sts.Status.UpdateRevision, Fingerprint: v.fingerprint, Image: v.image, Version: v.version,
	}, true
}

func (v voterTemplate) observedSourceGeneration(cluster *api.OpenBaoCluster) (int64, bool) {
	sts := v.sts
	if sts.DeletionTimestamp != nil || sts.UID == "" ||
		sts.Namespace != cluster.Namespace || sts.Name != portworkload.StableVoterStatefulSetName(cluster) ||
		sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 || sts.Status.ObservedGeneration < sts.Generation ||
		sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return 0, false
	}
	source, ok := v.sourceGeneration(cluster)
	if !ok || v.image == "" || portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != v.image {
		return 0, false
	}
	return source, true
}
