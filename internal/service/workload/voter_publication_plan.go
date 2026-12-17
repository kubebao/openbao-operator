package workload

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type voterPublicationAction uint8

const (
	waitForVoterRollout voterPublicationAction = iota
	rebindVoterRepair
	keepVoterTemplate
	holdVoterRetry
	deferVoterPromotion
	freezeVoterPartition
	restoreVoterMarkers
	withdrawVoterUpgrade
	activateDeferredVoterTemplate
	repairVoterTemplate
)

// planPublication selects the next step from one StatefulSet snapshot.
// A repair hold can outlive a failed publication. Rebind it to the matching
// template before deciding whether that template can accept a scale change.
func (v voterTemplate) planPublication(
	cluster *api.OpenBaoCluster, desired *appsv1.StatefulSet, fingerprint string,
) voterPublicationAction {
	if v.fingerprint != fingerprint {
		return v.planTemplateChange(cluster, desired)
	}
	if v.repair != "" && v.repair != fingerprint {
		return rebindVoterRepair
	}
	return v.planMatchingTemplate(cluster, desired, fingerprint)
}

// A matching template can still need a hold when the requested count changes.
func (v voterTemplate) planMatchingTemplate(
	cluster *api.OpenBaoCluster, desired *appsv1.StatefulSet, fingerprint string,
) voterPublicationAction {
	if v.scaleAllowed(cluster, desired, fingerprint) {
		return keepVoterTemplate
	}
	return v.planTemplateChange(cluster, desired)
}

func (v voterTemplate) planTemplateChange(
	cluster *api.OpenBaoCluster, desired *appsv1.StatefulSet,
) voterPublicationAction {
	if cluster.Status.Upgrade != nil && cluster.Status.Upgrade.Failure != nil {
		return holdVoterRetry
	}
	// Keep the promoted Pods when switching an idle BlueGreen workload to RollingUpdate.
	if v.isIdlePromotion(cluster, desired) {
		return deferVoterPromotion
	}
	// Raising the partition during replacement can recreate an upgraded Pod
	// at currentRevision. Keep the published template and configuration.
	if cluster.Status.Upgrade != nil || (v.marker != "" && v.sts.Status.ObservedGeneration < v.sts.Generation) {
		return waitForVoterRollout
	}
	if v.repair == "" && !v.hasDistinctRevisions() {
		return freezeVoterPartition
	}
	if v.marker == "" && v.publishedUpgrade(cluster) {
		return restoreVoterMarkers
	}
	// An unstarted upgrade can return to the running version under the
	// existing full partition without replacing a voter.
	current := *v.sts.Spec.Replicas
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas == current &&
		v.withdrawalRequested(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)) && v.canRefreshFrozenVoters(cluster) {
		return withdrawVoterUpgrade
	}
	// Finish the published count and version before changing either.
	if current != cluster.Spec.Replicas || pendingVersionUpgrade(cluster) || portworkload.PrefixChangesImage(cluster, v.sts, desired) {
		if v.deferred {
			return activateDeferredVoterTemplate
		}
		return waitForVoterRollout
	}
	return repairVoterTemplate
}

// Recheck the running images before revising a fully partitioned template.
// A withheld image must never become an OnDelete repair.
func (v voterTemplate) needsHeldImageCheck(action voterPublicationAction) bool {
	switch action {
	case activateDeferredVoterTemplate, repairVoterTemplate, withdrawVoterUpgrade:
		return v.deferred && !v.hasReplacementHold() && voterPartition(v.sts) >= *v.sts.Spec.Replicas
	default:
		return false
	}
}
