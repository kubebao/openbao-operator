package configuration

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	configbuilder "github.com/kubebao/openbao-operator/internal/adapter/config"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// RenderOptions selects the Raft peers and membership role of a workload pool.
type RenderOptions struct {
	RetryJoinLabelSelector string
	RetryJoinAsNonVoter    bool
}

// ValidateAuditFileStorage checks the same audit storage configuration as Render without publishing configuration.
func ValidateAuditFileStorage(cluster *openbaov1alpha1.OpenBaoCluster) error {
	return configbuilder.ValidateAuditFileStorageConfiguration(cluster)
}

// ValidateAuditDevices reports settings of spec.audit that Render refuses.
func ValidateAuditDevices(cluster *openbaov1alpha1.OpenBaoCluster) error {
	return configbuilder.ValidateAuditDevices(cluster)
}

// Render renders the operator-managed config.hcl for an OpenBaoCluster.
func Render(cluster *openbaov1alpha1.OpenBaoCluster, opts RenderOptions) (string, error) {
	renderedConfig, err := configbuilder.RenderHCL(cluster, configbuilder.InfrastructureDetails{
		HeadlessServiceName:    cluster.Name,
		Namespace:              cluster.Namespace,
		APIPort:                constants.PortAPI,
		ClusterPort:            constants.PortCluster,
		RetryJoinLabelSelector: opts.RetryJoinLabelSelector,
		RetryJoinAsNonVoter:    opts.RetryJoinAsNonVoter,
	})
	if err != nil {
		return "", fmt.Errorf("render config.hcl: %w", err)
	}

	return string(renderedConfig), nil
}
