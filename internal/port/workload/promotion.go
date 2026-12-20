package workload

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// DeferredVoterPromotion reports a fully partitioned configuration change
// on the promoted StatefulSet. Callers must also check every live voter
// against the published image before switching strategy or starting repair.
func DeferredVoterPromotion(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if cluster.Status.Upgrade != nil || cluster.Status.CurrentVersion == "" || cluster.Status.CurrentVersion != cluster.Spec.Version ||
		StableVoterRevision(cluster) == "" ||
		cluster.Status.BlueGreen.Phase != api.PhaseIdle || sts.Name != StableVoterStatefulSetName(cluster) ||
		sts.DeletionTimestamp != nil || sts.UID == "" || !resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return false
	}
	if !allPromotedVotersHeld(sts) {
		return false
	}
	a := sts.Annotations
	image := OpenBaoContainerImage(&sts.Spec.Template.Spec)
	if image == "" || a[constants.AnnotationResolvedMainImage] != image || a[constants.AnnotationVoterTemplateVersion] != cluster.Spec.Version ||
		a[constants.AnnotationVoterTemplateRepair] != "" || a[constants.AnnotationVoterRetryHold] != "" ||
		a[constants.AnnotationVoterDigestSource] != "" || a[constants.AnnotationVoterPrefixHold] != "" {
		return false
	}
	source, err := strconv.ParseInt(a[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || source < 1 || source > cluster.Generation {
		return false
	}
	fingerprint, deferred := strings.CutPrefix(a[constants.AnnotationVoterRolloutTemplate], DeferredVoterTemplatePrefix)
	if !deferred || len(fingerprint) != sha256.Size*2 {
		return false
	}
	_, err = hex.DecodeString(fingerprint)
	return err == nil
}

func allPromotedVotersHeld(sts *appsv1.StatefulSet) bool {
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	if sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType || rolling == nil || rolling.Partition == nil ||
		sts.Spec.Replicas == nil || *sts.Spec.Replicas < 1 || *rolling.Partition != *sts.Spec.Replicas ||
		!HasDistinctVoterRevisions(sts) || sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdatedReplicas != 0 ||
		sts.Status.Replicas != *sts.Spec.Replicas || sts.Status.CurrentReplicas != *sts.Spec.Replicas || sts.Status.ReadyReplicas != *sts.Spec.Replicas {
		return false
	}
	return true
}
