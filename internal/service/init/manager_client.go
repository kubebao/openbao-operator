package init

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func isUnrevisionedBootstrapPod(cluster *openbaov1alpha1.OpenBaoCluster, pod *corev1.Pod) bool {
	return pod.Name == cluster.Name+"-0"
}

// newOpenBaoClient keeps bootstrap HTTPS on the existing unrevisioned Pod DNS target.
func (m *Manager) newOpenBaoClient(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, error) {
	if strings.TrimSpace(cluster.Name) == "" || strings.TrimSpace(cluster.Namespace) == "" {
		return nil, fmt.Errorf("cluster name and namespace are required to build OpenBao client")
	}
	if !isUnrevisionedBootstrapPod(cluster, pod) {
		return nil, operatorerrors.WrapTransientConnection(fmt.Errorf("bootstrap HTTPS requires an unrevisioned voter"))
	}

	trust, err := openbaotls.ReadClientTrustBundle(ctx, m.clientset, cluster)
	if err != nil {
		return nil, err
	}

	clusterKey := string(cluster.UID)
	factory := m.clientMgr.FactoryFor(clusterKey, trust.CACert, trust.TLSServerName)
	if factory == nil {
		return nil, fmt.Errorf("client manager returned nil factory for cluster %s", clusterKey)
	}

	baseURL := fmt.Sprintf("https://%s.%s.%s.svc:%d", pod.Name, cluster.Name, cluster.Namespace, constants.PortAPI)
	client, err := factory.NewWithoutRedirects(baseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for %s: %w", baseURL, err)
	}
	return client, nil
}

func (m *Manager) observeBootstrapHealth(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	pod *corev1.Pod,
) (*openbao.Client, *portopenbao.HealthStatus, error) {
	client, err := m.newOpenBaoClient(ctx, cluster, pod)
	if err != nil {
		return nil, nil, err
	}

	healthCtx, cancel := context.WithTimeout(ctx, bootstrapHealthTimeout)
	defer cancel()
	health, err := client.BootstrapHealth(healthCtx)
	if err != nil {
		return nil, nil, operatorerrors.WrapTransientConnection(err)
	}
	return client, health, nil
}
