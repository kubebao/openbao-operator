package rolling

import (
	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func attemptInputs(cluster *api.OpenBaoCluster, voters int32) api.RollingUpgradeInputs {
	inputs := portworkload.RollingInputsFor(cluster).RollingUpgradeInputs
	inputs.Replicas = voters
	return inputs
}

func bindAttempt(cluster *api.OpenBaoCluster, id string, inputs api.RollingUpgradeInputs) {
	progress := cluster.Status.Upgrade
	progress.ExecutionID = id
	progress.Inputs = &inputs
}
