package raftops

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// NewClusterPodClient builds an OpenBao API client targeting a specific cluster pod.
func NewClusterPodClient(
	cluster *openbaov1alpha1.OpenBaoCluster,
	podName string,
	caCert []byte,
	clientFactory OpenBaoClientFactory,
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
		ClusterKey:    fmt.Sprintf("%s/%s", cluster.Namespace, cluster.Name),
		BaseURL:       ClusterPodURL(cluster, podName),
		CACert:        caCert,
		TLSServerName: portopenbao.ComputeTLSServerName(cluster),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenBao client for pod %s: %w", podName, err)
	}
	return apiClient, nil
}
