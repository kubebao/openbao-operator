package rolling

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// A new upgrade needs the full selected population. During replacement only
// the current voter may be missing or unhealthy. Both checks use the same
// StatefulSet count, voter names and one health observation per running Pod.
func (m *Manager) verifyClusterHealth(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	sts, voters, err := m.getVoterRolloutStatefulSet(ctx, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return transientClusterStatef(upgrade.ReasonClusterNotReady, "StatefulSet not found; cluster may not be fully initialized")
		}
		return err
	}
	if voters != portworkload.RollingVoters(cluster, sts) {
		return transientClusterStatef(upgrade.ReasonClusterNotReady, "waiting for voter growth from %d to %d", voters, portworkload.RollingInputsFor(cluster).Replicas)
	}

	pods, err := m.getClusterPods(ctx, cluster)
	if err != nil {
		return fmt.Errorf("failed to list cluster pods: %w", err)
	}
	target := currentResumeTargetPodName(cluster)
	if err := checkVoterPopulation(cluster, target, voters, sts.Status.ReadyReplicas, len(pods)); err != nil {
		return err
	}
	caCert, err := raftops.LoadClusterCACert(ctx, m.client, cluster)
	if err != nil {
		return fmt.Errorf("failed to get CA certificate: %w", err)
	}
	byName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		byName[pods[i].Name] = &pods[i]
	}
	var healthy int
	var leader string
	for ordinal := range voters {
		name := portworkload.StableVoterPodName(cluster, ordinal)
		ok, active, err := m.voterHealth(ctx, logger, cluster, caCert, byName[name], name, target)
		if err != nil {
			return err
		}
		if ok {
			healthy++
		}
		if active {
			if leader != "" {
				return fmt.Errorf("multiple leaders detected (%s and %s); possible split-brain", leader, name)
			}
			leader = name
		}
	}
	if quorum := requiredQuorum(voters); healthy < quorum {
		return transientClusterStatef(upgrade.ReasonQuorumLost, "cluster has lost quorum (%d/%d healthy, need %d)", healthy, voters, quorum)
	}
	if leader == "" {
		return transientClusterStatef(upgrade.ReasonLeaderUnknown, "no leader found in cluster")
	}
	cluster.Status.ActiveLeader = leader
	logger.Info("Rolling upgrade health verified", "healthyPods", healthy, "totalPods", voters, "targetPod", target, "leader", leader)
	return nil
}

func checkVoterPopulation(cluster *openbaov1alpha1.OpenBaoCluster, target string, voters, ready int32, pods int) error {
	if cluster.Status.Upgrade == nil {
		if ready != voters || pods != int(voters) {
			return transientClusterStatef(upgrade.ReasonClusterNotReady, "waiting for all %d voters (%d ready, %d present)", voters, ready, pods)
		}
		return nil
	}
	quorum := requiredQuorum(voters)
	if int(ready) >= quorum && pods >= quorum && pods <= int(voters) {
		return nil
	}
	msg := fmt.Sprintf("rolling upgrade requires quorum-ready replicas (%d/%d ready, %d present, need %d)", ready, voters, pods, quorum)
	if err := markResumeUpgradeTimeout(cluster, target); err != nil {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return transientClusterStatef(upgrade.ReasonClusterNotReady, "%s", msg)
}

func (m *Manager) voterHealth(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, caCert []byte, pod *corev1.Pod, name, target string) (bool, bool, error) {
	nonTarget := cluster.Status.Upgrade != nil && name != target
	if !portworkload.PodReady(pod) || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		switch {
		case nonTarget:
			return false, false, resumePodReadyBlocker(cluster, name, "non-target pod %s is not ready", name)
		case cluster.Status.Upgrade == nil:
			return false, false, transientClusterStatef(upgrade.ReasonClusterNotReady, "voter %s is not ready", name)
		default:
			return false, false, nil
		}
	}
	apiClient, err := raftops.NewClusterPodClient(cluster, name, caCert, m.clientFactory, raftops.ClusterPodClientOptions{})
	if err != nil {
		if nonTarget {
			return false, false, resumePodReadyBlocker(cluster, name, "non-target pod %s is unavailable: %w", name, err)
		}
		logger.V(1).Info("Failed to create client for pod", "pod", name, "error", err)
		return false, false, nil
	}
	healthy, err := apiClient.IsHealthy(ctx)
	if err != nil || !healthy {
		if nonTarget {
			return false, false, resumePodHealthBlocker(cluster, name, "non-target pod %s is unhealthy", name)
		}
		logger.V(1).Info("Health check failed for pod", "pod", name, "error", err)
		return false, false, nil
	}
	active, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
	if err == nil && !present {
		active, err = apiClient.IsLeader(ctx)
	}
	if err != nil {
		logger.V(1).Info("Leader check failed for pod", "pod", name, "error", err)
		return true, false, nil
	}
	return true, active, nil
}

func currentResumeTargetPodName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil || cluster.Status.Upgrade == nil || cluster.Status.Upgrade.CurrentPartition <= 0 {
		return ""
	}
	return portworkload.StableVoterPodName(cluster, cluster.Status.Upgrade.CurrentPartition-1)
}

func requiredQuorum(replicas int32) int {
	return int((replicas / 2) + 1)
}

func markResumeUpgradeTimeout(cluster *openbaov1alpha1.OpenBaoCluster, podName string) error {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return nil
	}
	if podName == "" {
		podName = "upgrade-target"
	}
	return failUpgradeIfStartedTimeout(cluster, podReadyTimeout(podName, cluster))
}

func resumePodReadyBlocker(cluster *openbaov1alpha1.OpenBaoCluster, podName string, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if timeoutErr := markResumeUpgradeTimeout(cluster, podName); timeoutErr != nil {
		return fmt.Errorf("%v: %w", err, timeoutErr)
	}
	return transientClusterState(upgrade.ReasonPodNotReady, err)
}

func resumePodHealthBlocker(cluster *openbaov1alpha1.OpenBaoCluster, podName string, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if timeoutErr := failUpgradeIfStartedTimeout(cluster, podHealthTimeout(podName, cluster)); timeoutErr != nil {
		return fmt.Errorf("%v: %w", err, timeoutErr)
	}
	return transientClusterState(upgrade.ReasonHealthCheckFailed, err)
}

func transientClusterState(reason string, err error) error {
	return operatorerrors.WithReason(
		reason,
		operatorerrors.WrapTransientClusterState(err),
	)
}

func transientClusterStatef(reason string, format string, args ...any) error {
	return transientClusterState(reason, fmt.Errorf(format, args...))
}
