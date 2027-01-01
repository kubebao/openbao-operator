package rolling

import (
	"github.com/go-logr/logr"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
)

func logStepDown(logger logr.Logger, cluster *api.OpenBaoCluster, event, pod string) {
	logging.LogAuditEvent(logger, event, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"pod":               pod,
		"target_version":    cluster.Status.Upgrade.TargetVersion,
		"from_version":      cluster.Status.Upgrade.FromVersion,
	})
}

// Persist the deadline before making a request. A lost response cannot
// restart the timer or authorize a second submission on the same samples.
func permitStepDown(logger logr.Logger, c *api.OpenBaoCluster, leader string) error {
	started := c.Status.Upgrade.LastStepDownTime
	if started == nil {
		core.SetStepDownRequested(&c.Status)
		metricsFor(c).IncrementStepDownTotal()
		logStepDown(logger, c, logging.EventStepDownStarted, leader)
		return portworkload.ErrVoterRolloutWaiting
	}
	if err := failUpgradeIfTimestampTimeout(c, started, stepDownTimeout(leader)); err != nil {
		metricsFor(c).IncrementStepDownFailures()
		return err
	}
	return nil
}
