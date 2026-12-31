package rolling

import (
	"context"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// transferLeadership reports whether the target no longer leads. Only the
// target receives the request, so a voter elected in the meantime keeps its
// leadership. A repeated pass is safe after a restart or a lost reply.
func (m *Manager) transferLeadership(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, target *corev1.Pod,
) (bool, error) {
	if *sts.Spec.Replicas == 1 {
		logger.Info("Skipping leader step-down for a single voter", "pod", target.Name)
		return true, nil
	}
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return false, err
	}
	leader, err := m.currentLeaderPodByLabel(ctx, cluster)
	if err != nil {
		logger.Info("Unable to determine the leader from Pod labels, asking the target", "pod", target.Name, "error", err)
	}
	if leader != "" && leader != target.Name {
		// The Raft check before the replacement confirms the label.
		return true, nil
	}
	if m.leaders == nil {
		return false, fmt.Errorf("%w: authenticated leader step-down is unavailable", errPartitionRetry)
	}
	// Log in first. A slow login cannot outdate the voter check that follows.
	request, err := m.leaders.PrepareVoterStepDown(ctx, cluster, target.Name)
	if portopenbao.IsRedirect(err) || (err == nil && request == nil) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: prepare step-down of leader %s: %w", errPartitionRetry, target.Name, err)
	}
	timeout := stepDownTimeout(target.Name)
	if err := failUpgradeIfTimestampTimeout(cluster, cluster.Status.Upgrade.LastStepDownTime, timeout); err != nil {
		metricsFor(cluster).IncrementStepDownFailures()
		return false, err
	}
	if err := m.checkStepDown(ctx, logger, cluster, sts, target); err != nil {
		return false, err
	}
	return false, requestStepDown(ctx, logger, cluster, target.Name, request)
}

// currentLeaderPodByLabel returns the current leader from pod labels, if the
// label state is unambiguous.
func (m *Manager) currentLeaderPodByLabel(ctx context.Context, cluster *api.OpenBaoCluster) (string, error) {
	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return "", fmt.Errorf("failed to list pods: %w", err)
	}

	leader, _, err := raftops.FindLeaderPodByLabel(pods)
	return leader, err
}

// The remaining voters must be able to take over before the leader steps down.
// Raft reads take time, so check the attempt and both objects again afterwards.
func (m *Manager) checkStepDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, target *corev1.Pod,
) error {
	if err := m.voterRolloutGuard.CheckVoterRestart(ctx, logger, cluster, sts, target.Name, true); err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	if err := m.checkReplacement(ctx, cluster, sts); err != nil {
		return err
	}
	live, _, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		return err
	}
	if live.UID != sts.UID || live.ResourceVersion != sts.ResourceVersion {
		return fmt.Errorf("%w: voter publication changed before the leader step-down", errPartitionRetry)
	}
	pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), live, target.Name)
	if err != nil {
		return fmt.Errorf("%w: recheck step-down target: %w", errPartitionRetry, err)
	}
	if pod.UID != target.UID || pod.ResourceVersion != target.ResourceVersion || pod.DeletionTimestamp != nil {
		return fmt.Errorf("%w: voter %s changed before the leader step-down", errPartitionRetry, target.Name)
	}
	return nil
}

func requestStepDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, pod string, request portopenbao.LeaderStepDown,
) error {
	logger.Info("Requesting leader step-down before replacing the voter", "pod", pod)
	if cluster.Status.Upgrade.LastStepDownTime == nil {
		metricsFor(cluster).IncrementStepDownTotal()
		logStepDown(logger, cluster, logging.EventStepDownStarted, pod)
	}
	core.SetStepDownRequested(&cluster.Status)
	err := request.StepDownLeader(ctx)
	if portopenbao.IsStatus(err, http.StatusUnauthorized) || portopenbao.IsStatus(err, http.StatusForbidden) {
		metricsFor(cluster).IncrementStepDownFailures()
		err = fmt.Errorf("OpenBao refused to step down leader %s: %w", pod, err)
		core.SetUpgradeFailed(&cluster.Status, upgrade.ReasonStepDownFailed, err.Error())
		return err
	}
	if err != nil {
		// The voter can step down even when its reply is lost.
		logger.Info("Leader step-down has an unknown outcome, checking the leader again", "pod", pod, "error", err.Error())
	}
	return nil
}

func recordStepDownCompleted(logger logr.Logger, cluster *api.OpenBaoCluster, pod string) {
	if cluster.Status.Upgrade.LastStepDownTime != nil {
		logStepDown(logger, cluster, logging.EventStepDownCompleted, pod)
	}
}

func logStepDown(logger logr.Logger, cluster *api.OpenBaoCluster, event, pod string) {
	logging.LogAuditEvent(logger, event, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"pod":               pod,
		"target_version":    cluster.Status.Upgrade.TargetVersion,
		"from_version":      cluster.Status.Upgrade.FromVersion,
	})
}
