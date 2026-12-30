package raftops

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/openbao"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ClusterPodClientOptions tunes controller-side OpenBao pod client behavior.
type ClusterPodClientOptions struct {
	ConnectionTimeout   time.Duration
	RequestTimeout      time.Duration
	SmartClientDisabled bool
}

// ReadClusterPodVersion reads the full version from the selected Pod. A
// redirect could return another server's version during a mixed rollout.
func ReadClusterPodVersion(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
) (string, error) {
	ca, err := openbaotls.LoadClusterTrustBundle(ctx, reader, cluster)
	if err != nil {
		return "", fmt.Errorf("load trust bundle for %s: %w", podName, err)
	}
	manager := openbao.NewClientManager(portopenbao.ClientConfig{
		ConnectionTimeout:   2 * time.Second,
		RequestTimeout:      2 * time.Second,
		SmartClientDisabled: true,
	})
	defer manager.Close()
	factory := manager.FactoryFor(string(cluster.UID), ca, portopenbao.ComputeTLSServerName(cluster))
	pod, err := factory.NewWithoutRedirects(ClusterPodURL(cluster, podName))
	if err != nil {
		return "", fmt.Errorf("create health client for %s: %w", podName, err)
	}
	health, err := pod.Health(ctx)
	if err != nil {
		return "", fmt.Errorf("read health for %s: %w", podName, err)
	}
	return health.Version, nil
}

// NewClusterPodClient builds an OpenBao API client targeting a specific cluster pod.
func NewClusterPodClient(
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	caCert []byte,
	clientFactory OpenBaoClientFactory,
	opts ClusterPodClientOptions,
) (portopenbao.ClusterActions, error) {
	if cluster == nil {
		return nil, fmt.Errorf("cluster is required")
	}
	if podName == "" {
		return nil, fmt.Errorf("pod name is required")
	}
	if clientFactory == nil {
		clientFactory = DefaultOpenBaoClientFactory
	}

	apiClient, err := clientFactory(portopenbao.ClientConfig{
		ClusterKey:          fmt.Sprintf("%s/%s", cluster.Namespace, cluster.Name),
		BaseURL:             ClusterPodURL(cluster, podName),
		CACert:              caCert,
		TLSServerName:       portopenbao.ComputeTLSServerName(cluster),
		ConnectionTimeout:   opts.ConnectionTimeout,
		RequestTimeout:      opts.RequestTimeout,
		SmartClientDisabled: opts.SmartClientDisabled,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for pod %s: %w", podName, err)
	}
	return apiClient, nil
}

// IsClusterPodLeader checks whether a specific cluster pod currently serves as leader.
func IsClusterPodLeader(
	ctx context.Context,
	k8sClient client.Client,
	clientFactory OpenBaoClientFactory,
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	opts ClusterPodClientOptions,
) (bool, error) {
	caCert, err := LoadClusterCACert(ctx, k8sClient, cluster)
	if err != nil {
		return false, fmt.Errorf("failed to load cluster trust bundle: %w", err)
	}

	apiClient, err := NewClusterPodClient(cluster, podName, caCert, clientFactory, opts)
	if err != nil {
		return false, err
	}

	isLeader, err := apiClient.IsLeader(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check leadership for pod %s: %w", podName, err)
	}

	return isLeader, nil
}
