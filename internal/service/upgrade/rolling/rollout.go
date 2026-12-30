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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

var errPartitionRetry = errors.New("StatefulSet partition update requires retry")

// A release can commit before the checkpoint. Observe the published voters
// before deciding whether to wait, replace one Pod or confirm progress.
func (m *Manager) performPodByPodUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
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
	if settled, err := m.previousStepDownsSettled(ctx, cluster); err != nil || !settled {
		return false, err
	}
	switch step.Action {
	case portworkload.ReleaseVoterPartition, portworkload.RepairVoter:
		return false, m.replaceUpgradeVoter(ctx, logger, cluster, sts, step)
	case portworkload.ConfirmVoter:
		return m.confirmUpgradeVoter(ctx, logger, cluster, sts, step, started)
	case portworkload.VerifyVoters:
		return true, nil
	default:
		return false, nil
	}
}

func (m *Manager) nextUpgradeVoter(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) (portworkload.VoterStep, error) {
	if !m.executionTemplateObserved(sts, cluster) {
		return portworkload.VoterStep{}, fmt.Errorf("%w: waiting for the accepted voter template", errPartitionRetry)
	}
	activation := portworkload.VoterActivation{UpgradePartition: &cluster.Status.Upgrade.CurrentPartition}
	step, err := resourceapply.NextVoter(ctx, m.jobReader(), sts, activation)
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return portworkload.VoterStep{}, fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	return step, err
}

func activationTimeout(cluster *openbaov1alpha1.OpenBaoCluster) upgradeTimeoutSpec {
	if partition := cluster.Status.Upgrade.CurrentPartition; partition > 0 {
		return podRevisionTimeout(portworkload.StableVoterPodName(cluster, partition-1), cluster)
	}
	return podHealthTimeout("voter rollout", cluster)
}

func (m *Manager) confirmUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	step portworkload.VoterStep, started time.Time,
) (bool, error) {
	if *sts.Spec.Replicas > 1 {
		if _, settled, err := m.observeStepDown(ctx, cluster, step.Pod.Name); err != nil || !settled {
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
	// Recheck the execution even if a previous release committed before
	// the checkpoint. ReleaseVoter skips an already released partition.
	if err := m.releaseUpgradeVoter(ctx, cluster, sts, step.Ordinal); err != nil {
		return false, err
	}
	if step.Ordinal == 0 {
		return true, nil
	}
	recordCompletedTargetPodUpgrade(logger, cluster, step.Ordinal, started)
	return false, nil
}

func (m *Manager) replaceUpgradeVoter(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet,
	step portworkload.VoterStep,
) error {
	settled, err := m.ensureTargetPodLeadershipTransferred(ctx, logger, cluster, sts, step.Pod)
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
	target *corev1.Pod,
) (bool, error) {
	podName := target.Name
	if *sts.Spec.Replicas == 1 {
		logger.Info("Skipping leader step-down for single-replica rolling upgrade", "pod", podName)
		return true, nil
	}

	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return false, err
	}
	leaderPodName, err := m.currentLeaderPodByLabel(ctx, cluster)
	if err != nil {
		logger.Info("Unable to determine current leader from pod labels; attempting safe step-down", "error", err)
	}

	if leaderPodName != "" && leaderPodName != podName {
		_, settled, err := m.observeStepDown(ctx, cluster, podName)
		return settled, err
	}

	logger.Info("Initiating leader step-down before updating pod", "pod", podName, "currentLeader", leaderPodName)
	return m.stepDownLeader(ctx, logger, cluster, sts, target)
}

func recordCompletedTargetPodUpgrade(
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	ordinal int32,
	podStartTime time.Time,
) {
	metrics := metricsFor(cluster)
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

// Starting an upgrade acquires a full partition. Only a fresh start can
// raise it. A resumed rollout observes the live boundary before any write.
func (m *Manager) lockUpgrade(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, replicas int32) error {
	if !m.executionTemplateObserved(sts, cluster) {
		return fmt.Errorf("%w: waiting for the published voter template", errPartitionRetry)
	}
	return m.partitionError(ctx, sts, resourceapply.PatchVoterRollout(ctx, m.client, sts, portworkload.WithPartition(sts, replicas)))
}

func (m *Manager) partitionError(ctx context.Context, observed *appsv1.StatefulSet, err error) error {
	if err == nil {
		return nil
	}
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: %w", errPartitionRetry, operatorerrors.WrapTransientKubernetesAPI(err))
	}
	if errors.Is(err, portworkload.ErrVoterRolloutWaiting) {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	// A lost reply can follow a committed release. Never infer that the
	// target is ready or retry the old patch against a newer observation.
	if operatorerrors.IsTransientKubernetesAPI(err) || operatorerrors.IsInterruptedResponse(err) {
		current := &appsv1.StatefulSet{}
		if readErr := m.jobReader().Get(ctx, client.ObjectKeyFromObject(observed), current); readErr != nil ||
			current.UID != observed.UID || current.ResourceVersion != observed.ResourceVersion {
			return fmt.Errorf("%w: reobserve voter partition after uncertain write: %w", errPartitionRetry, err)
		}
	}
	return fmt.Errorf("failed to update StatefulSet partition: %w", err)
}

func (m *Manager) waitForPodHealthy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
	if err := failUpgradeIfStartedTimeout(cluster, podHealthTimeout(podName, cluster)); err != nil {
		return false, err
	}
	return m.podHealthy(ctx, logger, cluster, podName)
}
