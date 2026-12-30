package workload

import (
	"fmt"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// RequireRollingUpdate rejects retired intent and unfinished handoffs. A
// compatible controller can retain the idle record of a promoted voter set
// after it accepts RollingUpdate. The record is not a request to switch.
func RequireRollingUpdate(cluster *api.OpenBaoCluster) error {
	if cluster == nil {
		return fmt.Errorf("a cluster is required to verify the upgrade strategy")
	}
	if DesiredStrategy(cluster) != api.UpdateStrategyRollingUpdate {
		return fmt.Errorf("set spec.upgrade.strategy to RollingUpdate on a compatible operator before upgrading")
	}
	if u := cluster.Spec.Upgrade; u != nil {
		if u.BlueGreen != nil || (u.Requests != nil && (u.Requests.Promote != "" || u.Requests.Rollback != "")) {
			return fmt.Errorf("remove spec.upgrade.blueGreen and promotion or rollback requests after the previous operator accepts RollingUpdate")
		}
	}
	status := &cluster.Status
	bg := status.BlueGreen
	if status.AcceptedUpgradeStrategy != api.UpdateStrategyRollingUpdate && (bg != nil || status.AcceptedUpgradeStrategy != "") {
		return fmt.Errorf("wait for the previous operator to record status.acceptedUpgradeStrategy as RollingUpdate")
	}
	if bg == nil {
		return nil
	}
	if !settledHandoff(bg) {
		return fmt.Errorf("finish or recover the BlueGreen operation on the previous operator before upgrading")
	}
	if pool := status.ServingVoters(); pool != nil && pool.Revision != bg.BlueRevision {
		return fmt.Errorf("the serving voter revision disagrees with the completed BlueGreen handoff")
	}
	return nil
}

func settledHandoff(bg *api.BlueGreenStatus) bool {
	return bg.Phase == api.PhaseIdle && bg.GreenRevision == "" && bg.GreenImage == "" &&
		bg.GreenVersion == "" && bg.GreenReplicas == 0 &&
		bg.OperationID == "" && bg.ValidationHook == nil && !bg.ManualPromotionRequired &&
		bg.StartTime == nil && bg.RollbackStartTime == nil && bg.JobFailureCount == 0 && bg.LastJobFailure == ""
}
