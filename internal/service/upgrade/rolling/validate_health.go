package rolling

import (
	"context"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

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
	if sts.Status.ReadyReplicas != voters || len(pods) != int(voters) {
		return transientClusterStatef(upgrade.ReasonClusterNotReady, "waiting for all %d voters (%d ready, %d present)", voters, sts.Status.ReadyReplicas, len(pods))
	}
	caCert, err := openbaotls.LoadClusterTrustBundle(ctx, m.client, cluster)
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
		ok, active, err := m.voterHealth(ctx, logger, cluster, caCert, byName[name], name)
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
	if healthy != int(voters) {
		return transientClusterStatef(upgrade.ReasonClusterNotReady, "waiting for all %d voters to be healthy", voters)
	}
	if leader == "" {
		return transientClusterStatef(upgrade.ReasonLeaderUnknown, "no leader found in cluster")
	}
	cluster.Status.ActiveLeader = leader
	logger.Info("Rolling upgrade health verified", "healthyPods", healthy, "totalPods", voters, "leader", leader)
	return nil
}

// getClusterPods selects the stable voter pool.
func (m *Manager) getClusterPods(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) ([]corev1.Pod, error) {
	podList := &corev1.PodList{}
	selector := client.MatchingLabels{
		constants.LabelAppInstance:  cluster.Name,
		constants.LabelAppName:      constants.LabelValueAppNameOpenBao,
		constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
	}
	if err := m.jobReader().List(ctx, podList, client.InNamespace(cluster.Namespace), selector); err != nil {
		return nil, err
	}
	name := portworkload.StableVoterStatefulSetName(cluster)
	return slices.DeleteFunc(podList.Items, func(pod corev1.Pod) bool {
		_, ok := resourceidentity.StatefulSetPodOrdinal(name, pod.Name)
		return !ok || pod.Labels[constants.LabelOpenBaoComponent] == constants.ComponentBackup
	}), nil
}

func (m *Manager) voterHealth(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, caCert []byte, pod *corev1.Pod, name string) (bool, bool, error) {
	if !portworkload.PodReady(pod) || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return false, false, transientClusterStatef(upgrade.ReasonClusterNotReady, "voter %s is not ready", name)
	}
	apiClient, err := raftops.NewClusterPodClient(cluster, name, caCert, m.clientFactory)
	if err != nil {
		logger.V(1).Info("Failed to create client for pod", "pod", name, "error", err)
		return false, false, nil
	}
	healthy, err := apiClient.IsHealthy(ctx)
	if err != nil || !healthy {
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

func (m *Manager) podHealthy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, podName string) (bool, error) {
	caCert, err := openbaotls.LoadClusterTrustBundle(ctx, m.client, cluster)
	if err != nil {
		logger.V(1).Info("CA certificate not available yet while checking Pod health", "pod", podName, "error", err)
		return false, nil
	}

	apiClient, err := raftops.NewClusterPodClient(cluster, podName, caCert, m.clientFactory)
	if err != nil {
		if operatorerrors.IsTransientConnection(err) {
			logger.V(1).Info("Transient connection error creating client while checking Pod health", "pod", podName, "error", err)
			return false, nil
		}
		return false, fmt.Errorf("failed to create OpenBao client for health check on pod %s: %w", podName, err)
	}

	healthy, err := apiClient.IsHealthy(ctx)
	if err != nil {
		logger.V(1).Info("Health check error for voter", "pod", podName, "error", err)
		return false, nil
	}
	if !healthy {
		logger.V(1).Info("Waiting for pod health on voter", "pod", podName)
		return false, nil
	}

	return true, nil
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
