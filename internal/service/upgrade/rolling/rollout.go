package rolling

import (
	"context"
	"errors"
	"fmt"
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

// performPodByPodUpgrade checks one ordinal from the accepted upgrade. A
// released partition is never a completion receipt. Wait for the actual Pod.
func (m *Manager) performPodByPodUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, metrics *upgrade.Metrics) (bool, error) {
	target, complete, err := nextRolloutTargetPod(cluster)
	if err != nil || complete {
		return complete, err
	}
	if err := failUpgradeIfStartedTimeout(cluster, podRevisionTimeout(target.Name, cluster)); err != nil {
		return false, err
	}
	started := time.Now()
	sts, replicas, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return false, err
	}
	if target.Ordinal < 0 || target.Ordinal >= replicas || sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return false, fmt.Errorf("%w: invalid partition for rolling target %s", errPartitionRetry, target.Name)
	}
	pod, err := m.observeTarget(ctx, cluster, sts, target.Name)
	if err != nil {
		return false, err
	}
	switch portworkload.AssessVoter(sts, pod, target.Ordinal) {
	case portworkload.WaitForVoter:
		return false, nil
	case portworkload.ReplaceVoter, portworkload.RepairReleasedVoter:
		return false, m.replaceUpgradeVoter(ctx, logger, cluster, sts, target, pod, metrics)
	case portworkload.ConfirmVoter:
		ready, err := m.confirmUpgradeVoter(ctx, logger, cluster, sts, target, pod, metrics)
		if err != nil || !ready {
			return false, err
		}
	}
	if target.Ordinal == 0 {
		return true, nil
	}
	recordCompletedTargetPodUpgrade(logger, cluster, metrics, target, started)
	return false, nil
}

func (m *Manager) confirmUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	target rolloutTargetPod, pod *corev1.Pod, metrics *upgrade.Metrics,
) (bool, error) {
	if *sts.Spec.Replicas > 1 {
		if _, settled, err := m.observeStepDown(ctx, cluster, target.Name, metrics); err != nil || !settled {
			return false, err
		}
	}
	// The last Pod already released is checked with the entire pool during
	// finalization. Do not start a second, incompatible observation here.
	if target.Ordinal == 0 && portworkload.VoterPartition(sts) == 0 {
		return true, nil
	}
	if target.Ordinal > 0 {
		if healthy, err := m.waitForPodHealthy(ctx, logger, cluster, target.Name); err != nil || !healthy {
			return false, err
		}
	}
	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, pod, false); err != nil {
		return false, err
	}
	return true, m.releaseUpgradeVoter(ctx, cluster, sts, target.Ordinal)
}

func (m *Manager) replaceUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	target rolloutTargetPod, pod *corev1.Pod, metrics *upgrade.Metrics,
) error {
	settled, err := m.ensureTargetPodLeadershipTransferred(ctx, logger, cluster, sts, target, metrics)
	if err != nil || !settled {
		return err
	}
	if err := m.checkRaftVoterRollout(ctx, logger, cluster, sts, pod, true); err != nil {
		return err
	}
	if portworkload.VoterPartition(sts) > target.Ordinal {
		return m.releaseUpgradeVoter(ctx, cluster, sts, target.Ordinal)
	}
	// The partition already allows this revision. Repair only the stale
	// instance observed before checking leadership and voter health.
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return err
	}
	err = resourceapply.DeleteVoter(ctx, m.jobReader(), m.client, sts, pod)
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

type rolloutTargetPod struct {
	Ordinal int32
	Name    string
}

func nextRolloutTargetPod(cluster *openbaov1alpha1.OpenBaoCluster) (rolloutTargetPod, bool, error) {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return rolloutTargetPod{}, false, fmt.Errorf("upgrade state is nil")
	}

	currentPartition := cluster.Status.Upgrade.CurrentPartition
	if currentPartition == 0 {
		return rolloutTargetPod{}, true, nil
	}

	targetOrdinal := currentPartition - 1
	return rolloutTargetPod{
		Ordinal: targetOrdinal,
		Name:    portworkload.StableVoterPodName(cluster, targetOrdinal),
	}, false, nil
}

func (m *Manager) ensureTargetPodLeadershipTransferred(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	target rolloutTargetPod, metrics *upgrade.Metrics,
) (bool, error) {
	if *sts.Spec.Replicas == 1 {
		logger.Info("Skipping leader step-down for single-replica rolling upgrade", "pod", target.Name)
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

	if leaderPodName != "" && leaderPodName != target.Name {
		_, settled, err := m.observeStepDown(ctx, cluster, target.Name, metrics)
		return settled, err
	}

	logger.Info("Initiating leader step-down before updating pod", "pod", target.Name, "currentLeader", leaderPodName)
	return m.stepDownLeader(ctx, logger, cluster, target.Name, metrics)
}

func recordCompletedTargetPodUpgrade(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	metrics *upgrade.Metrics,
	target rolloutTargetPod,
	podStartTime time.Time,
) {
	core.SetUpgradeProgress(&cluster.Status, target.Ordinal, target.Ordinal)

	podDuration := time.Since(podStartTime).Seconds()
	metrics.RecordPodDuration(podDuration, target.Name)
	metrics.SetPodsCompleted(len(cluster.Status.Upgrade.CompletedPods))
	metrics.SetPartition(target.Ordinal)

	logger.Info("Pod upgrade completed",
		"pod", target.Name,
		"duration", podDuration,
		"remainingPartition", target.Ordinal)
}
