package rolling

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func (m *Manager) executionTemplateObserved(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster) bool {
	if !upgrade.RollingPublicationBound(cluster.Status.Upgrade) {
		// Starts, retries and older attempts need the current generation.
		return statefulSetTemplateCurrent(sts, cluster)
	}
	if m.voterRolloutGuard == nil {
		return false
	}
	publication, ok := m.voterRolloutGuard.ObserveVoterUpgrade(cluster, sts)
	return ok && upgrade.MatchesRollingPublication(cluster, sts, publication)
}

func (m *Manager) newRollingPublicationID(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster, id string) string {
	if m.voterRolloutGuard == nil {
		return ""
	}
	publication, ok := m.voterRolloutGuard.ObserveVoterUpgrade(cluster, sts)
	if !ok {
		return ""
	}
	return upgrade.NewRollingPublicationID(cluster, sts, publication, id, publishedReadinessDeadline(cluster, sts))
}

// The template binds the hash, but a ConfigMap can change independently. Check
// the mounted bytes again before each disruptive action on a bound attempt.
func (m *Manager) checkReplacementConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if !upgrade.RollingPublicationBound(cluster.Status.Upgrade) {
		return nil
	}
	if err := m.voterRolloutGuard.CheckVoterUpgradeConfig(ctx, cluster, sts); err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	return nil
}
