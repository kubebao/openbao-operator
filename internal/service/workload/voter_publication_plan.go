package workload

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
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
	refreshVoterPreparation
	restoreVoterMarkers
	withdrawVoterUpgrade
	activateDeferredVoterTemplate
	repairVoterTemplate
)

// planPublication selects the next step from one StatefulSet snapshot.
// A repair hold can outlive a failed publication. Rebind it to the matching
// template before deciding whether that template can accept a scale change.
func (v voterTemplate) planPublication(
	cluster *api.OpenBaoCluster, desired *appsv1.StatefulSet, fingerprint string, idlePromotion bool,
) voterPublicationAction {
	if v.fingerprint == fingerprint {
		if v.repair != "" && v.repair != fingerprint {
			return rebindVoterRepair
		}
		// A matching template can still need a hold on scale changes.
		if v.scaleAllowed(cluster, desired) {
			return keepVoterTemplate
		}
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.Failure != nil {
		if progress.Inputs != nil && progress.TargetVersion != cluster.Spec.Version {
			return waitForVoterRollout
		}
		return holdVoterRetry
	}
	// Keep the promoted Pods when switching an idle BlueGreen workload to RollingUpdate.
	if idlePromotion {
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
	return v.planInterruptedPublication(cluster, desired)
}

func (v voterTemplate) planInterruptedPublication(cluster *api.OpenBaoCluster, desired *appsv1.StatefulSet) voterPublicationAction {
	if v.marker == "" && (v.publishedUpgrade(cluster) || v.changesVersion(cluster) && v.version == cluster.Spec.Version) {
		return restoreVoterMarkers
	}
	// An unstarted upgrade can return to the running version under the
	// existing full partition without replacing a voter.
	current := *v.sts.Spec.Replicas
	if desired.Spec.Replicas != nil && *desired.Spec.Replicas == current &&
		v.withdrawalRequested(cluster, portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec)) && v.canWithdrawVoters(cluster) {
		return withdrawVoterUpgrade
	}
	// A new request or new defaults can supersede an unopened upgrade.
	// Replace only a fully held target at the same population.
	if v.canRefreshPreparation(cluster, desired) {
		return refreshVoterPreparation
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

func (v voterTemplate) canRefreshPreparation(c *api.OpenBaoCluster, desired *appsv1.StatefulSet) bool {
	if desired.Spec.Replicas == nil || *desired.Spec.Replicas != *v.sts.Spec.Replicas || v.marker == "" || !v.canWithdrawVoters(c) {
		return false
	}
	if v.version != c.Spec.Version && !v.changesVersion(c) {
		return false
	}
	target, err := renderedTarget(v.sts, desired)
	return err == nil && approvedRollingTarget(c, v.sts, target)
}

func approvedRollingTarget(c *api.OpenBaoCluster, existing *appsv1.StatefulSet, target string) bool {
	lock := c.Status.OperationLock
	if existing == nil || lock == nil || lock.Operation != api.ClusterOperationUpgrade || lock.Holder != constants.UpgradeLockHolder {
		return false
	}
	p := c.Status.RollingPreparation()
	if p == nil || p.Attempt == "" || p.PoolUID != string(existing.UID) || p.FromVersion != c.Status.CurrentVersion || p.TargetVersion != c.Spec.Version || p.TargetHash != target {
		return false
	}
	return !p.SnapshotStopping && (p.SnapshotJob == "" || p.SnapshotComplete && p.SnapshotUID != "")
}

// Recheck the running images before revising a fully partitioned template.
// A withheld image must never become an OnDelete repair.
func (v voterTemplate) needsHeldImageCheck(action voterPublicationAction) bool {
	switch action {
	case activateDeferredVoterTemplate, repairVoterTemplate, withdrawVoterUpgrade:
		return v.deferred && !v.hasReplacementHold() && portworkload.VoterPartition(v.sts) >= *v.sts.Spec.Replicas
	default:
		return false
	}
}
