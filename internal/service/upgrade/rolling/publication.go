package rolling

import (
	"context"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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

// statefulSetTemplateCurrent binds the rendered template to the desired cluster
// generation without comparing an image tag with its verified digest.
func statefulSetTemplateCurrent(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster) bool {
	return sts.Annotations[constants.AnnotationClusterGeneration] == strconv.FormatInt(cluster.Generation, 10) &&
		sts.Status.ObservedGeneration >= sts.Generation
}

func attemptInputs(cluster *api.OpenBaoCluster, voters int32) api.RollingUpgradeInputs {
	inputs := portworkload.RollingInputsFor(cluster).RollingUpgradeInputs
	inputs.Replicas = voters
	return inputs
}

func bindAttempt(cluster *api.OpenBaoCluster, id string, inputs api.RollingUpgradeInputs) {
	progress := cluster.Status.Upgrade
	progress.ExecutionID = id
	// Even a single voter needs its accepted target after partition zero.
	progress.Inputs = &inputs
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

// All voters mount a specific configuration, including single-voter
// upgrades and retries that have no bound publication ID. Read the source
// again after the Raft checks, just before authorizing replacement.
func (m *Manager) checkVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if m.voterRolloutGuard == nil {
		return fmt.Errorf("voter configuration guard is unavailable")
	}
	return m.voterRolloutGuard.CheckVoterConfig(ctx, cluster, sts)
}

// A partition patch checks the StatefulSet resource version. A pause,
// restore or superseding operation can change the cluster independently.
func (m *Manager) checkReplacement(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if err := m.checkVoterConfig(ctx, cluster, sts); err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	live := &api.OpenBaoCluster{}
	if err := m.jobReader().Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return fmt.Errorf("%w: recheck rolling upgrade: %w", errPartitionRetry, err)
	}
	if !portworkload.CurrentRollingRequest(cluster, live) || !sameRollingStep(cluster.Status.Upgrade, live.Status.Upgrade) {
		return fmt.Errorf("%w: %w", errPartitionRetry, rollingAttemptChanged())
	}
	return nil
}

// Step-down can update its timestamp during this pass. It cannot change
// the attempt, its snapshot or the ordinal that the checkpoint authorizes.
func sameRollingStep(before, live *api.UpgradeProgress) bool {
	return before != nil && live != nil && live.CompletedAt == nil && live.Failure == nil &&
		ptr.Equal(live.Inputs, before.Inputs) && live.ExecutionID == before.ExecutionID && live.TargetVersion == before.TargetVersion &&
		live.FromVersion == before.FromVersion && live.StartedAt.Equal(before.StartedAt) &&
		live.PreUpgradeSnapshotJobName == before.PreUpgradeSnapshotJobName &&
		live.CurrentPartition == before.CurrentPartition
}
