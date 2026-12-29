package rolling

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// A release can commit before the checkpoint. Observe the published voters
// before deciding whether to wait, replace one Pod or confirm progress.
func (m *Manager) performPodByPodUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, metrics *upgrade.Metrics) (bool, error) {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return false, fmt.Errorf("upgrade state is nil")
	}
	if err := failUpgradeIfStartedTimeout(cluster, activationTimeout(cluster)); err != nil {
		return false, err
	}
	started := time.Now()
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return false, err
	}
	step, err := m.nextUpgradeVoter(ctx, cluster, sts)
	if err != nil || step.Action == portworkload.WaitForVoter {
		return false, err
	}
	if settled, err := m.previousStepDownsSettled(ctx, cluster, metrics); err != nil || !settled {
		return false, err
	}
	switch step.Action {
	case portworkload.ReleaseVoterPartition, portworkload.RepairVoter:
		return false, m.replaceUpgradeVoter(ctx, logger, cluster, sts, step, metrics)
	case portworkload.ConfirmVoter:
		return m.confirmUpgradeVoter(ctx, logger, cluster, sts, step, metrics, started)
	case portworkload.VerifyVoters:
		return true, nil
	default:
		return false, nil
	}
}

func activationTimeout(cluster *openbaov1alpha1.OpenBaoCluster) upgradeTimeoutSpec {
	if partition := cluster.Status.Upgrade.CurrentPartition; partition > 0 {
		return podRevisionTimeout(portworkload.StableVoterPodName(cluster, partition-1), cluster)
	}
	return podHealthTimeout("voter rollout", cluster)
}

func (m *Manager) confirmUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	step portworkload.VoterStep, metrics *upgrade.Metrics, started time.Time,
) (bool, error) {
	if *sts.Spec.Replicas > 1 {
		if _, settled, err := m.observeStepDown(ctx, cluster, step.Pod.Name, metrics); err != nil || !settled {
			return false, err
		}
	}
	// The last Pod already released is checked with the entire pool during
	// finalization. Do not start a second, incompatible observation here.
	if step.Ordinal == 0 && !step.NeedsRelease {
		return true, nil
	}
	if step.Ordinal > 0 {
		if healthy, err := m.waitForPodHealthy(ctx, logger, cluster, step.Pod.Name); err != nil || !healthy {
			return false, err
		}
	}
	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, step.Pod, false); err != nil {
		return false, err
	}
	if step.NeedsRelease {
		if err := m.releaseUpgradeVoter(ctx, cluster, sts, step.Ordinal); err != nil {
			return false, err
		}
	} else if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return false, err
	}
	if step.Ordinal == 0 {
		return true, nil
	}
	recordCompletedTargetPodUpgrade(logger, cluster, metrics, step.Ordinal, started)
	return false, nil
}

func (m *Manager) replaceUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	step portworkload.VoterStep, metrics *upgrade.Metrics,
) error {
	settled, err := m.ensureTargetPodLeadershipTransferred(ctx, logger, cluster, sts, step.Pod, metrics)
	if err != nil || !settled {
		return err
	}
	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, step.Pod, true); err != nil {
		return err
	}
	if step.Action == portworkload.ReleaseVoterPartition {
		return m.releaseUpgradeVoter(ctx, cluster, sts, step.Ordinal)
	}
	// Repair only the released instance observed before checking leadership
	// and voter health.
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return err
	}
	err = resourceapply.DeleteVoter(ctx, m.jobReader(), m.client, sts, step.Pod)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	return err
}

func (m *Manager) releaseUpgradeVoter(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, ordinal int32) error {
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return err
	}
	return m.partitionError(ctx, sts, resourceapply.ReleaseVoter(ctx, m.client, sts, ordinal))
}

func (m *Manager) ensureTargetPodLeadershipTransferred(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	target *corev1.Pod, metrics *upgrade.Metrics,
) (bool, error) {
	podName := target.Name
	if *sts.Spec.Replicas == 1 {
		logger.Info("Skipping leader step-down for single-replica rolling upgrade", "pod", podName)
		return true, nil
	}

	if !m.executionTemplateObserved(sts, cluster) {
		return false, fmt.Errorf("%w: waiting for the accepted voter template before leader transfer", errPartitionRetry)
	}
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return false, err
	}
	leaderPodName, err := m.currentLeaderPodByLabel(ctx, cluster)
	if err != nil {
		logger.Info("Unable to determine current leader from pod labels; attempting safe step-down", "error", err)
	}

	if leaderPodName != "" && leaderPodName != podName {
		_, settled, err := m.observeStepDown(ctx, cluster, podName, metrics)
		return settled, err
	}

	logger.Info("Initiating leader step-down before updating pod", "pod", podName, "currentLeader", leaderPodName)
	return m.stepDownLeader(ctx, logger, cluster, sts, target, metrics)
}

func recordCompletedTargetPodUpgrade(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	ordinal int32,
	podStartTime time.Time,
) {
	if slices.Contains(cluster.Status.Upgrade.CompletedPods, ordinal) {
		cluster.Status.Upgrade.CurrentPartition = ordinal
	} else {
		core.SetUpgradeProgress(&cluster.Status, ordinal, ordinal)
		podName := portworkload.StableVoterPodName(cluster, ordinal)
		duration := time.Since(podStartTime).Seconds()
		metrics.RecordPodDuration(duration, podName)
		logger.Info("Pod upgrade completed", "pod", podName, "duration", duration, "remainingPartition", ordinal)
	}
	metrics.SetPodsCompleted(len(cluster.Status.Upgrade.CompletedPods))
	metrics.SetPartition(ordinal)
}
