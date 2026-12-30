package openbaocluster

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// ReconcilePrerequisiteConditions evaluates and applies the status conditions for
// prerequisites that the operator can observe directly.
func (a *Applications) ReconcilePrerequisiteConditions(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	state *StatusState,
) {
	deps := a.config.StatusDependencies
	integrations := a.config.StatusIntegration
	statusops.APIServerNetworkReady.Apply(cluster, EvaluateAPIServerNetwork(ctx, integrations, cluster))
	statusops.TLSReady.Apply(cluster, statusops.EvaluateTLSReadiness(ctx, deps.Reader, cluster))

	if portopenbao.UsesACMEMode(cluster) {
		statusops.ACMEIntegrationReady.Apply(cluster, EvaluateACMEIntegration(ctx, integrations, cluster))
	} else {
		statusops.ACMEIntegrationReady.Remove(cluster)
	}
	if cache, applies := state.EvaluateACMECacheReadiness(ctx, deps.Reader, cluster); applies {
		statusops.ACMECacheReady.Apply(cluster, cache)
	} else {
		statusops.ACMECacheReady.Remove(cluster)
	}
	if storage, applies := statusops.EvaluateAuditFileStorageReadiness(ctx, deps.Reader, cluster); applies {
		statusops.AuditFileStorageReady.Apply(cluster, storage)
	} else {
		statusops.AuditFileStorageReady.Remove(cluster)
	}

	if gateway := cluster.Spec.Gateway; gateway != nil && gateway.Enabled {
		statusops.GatewayIntegrationReady.Apply(cluster, EvaluateGatewayIntegration(ctx, integrations, cluster))
	} else {
		statusops.GatewayIntegrationReady.Remove(cluster)
	}
	if ingress := cluster.Spec.Ingress; ingress != nil && ingress.Enabled {
		statusops.IngressIntegrationReady.Apply(cluster, EvaluateIngressIntegration(ctx, integrations, cluster))
	} else {
		statusops.IngressIntegrationReady.Remove(cluster)
	}

	if cluster.Spec.Backup != nil {
		result, err := EvaluateBackupConfiguration(ctx, deps.Reader, cluster)
		if err != nil {
			result = unknownPrerequisite("evaluate backup Job prerequisites", err)
		}
		statusops.BackupConfigurationReady.Apply(cluster, result)
	} else {
		statusops.BackupConfigurationReady.Remove(cluster)
	}
	applyCloudUnsealIdentityStatus(ctx, deps, cluster)
}

func unknownPrerequisite(action string, err error) statusops.ConditionResult {
	return statusops.ConditionResult{Status: metav1.ConditionUnknown, Reason: constants.ReasonUnknown, Message: fmt.Sprintf("Failed to %s: %v", action, err)}
}

func applyCloudUnsealIdentityStatus(
	ctx context.Context,
	deps StatusDependencies,
	cluster *openbaov1alpha1.OpenBaoCluster,
) {
	result, applicable, err := EvaluateCloudUnsealIdentity(ctx, deps.Reader, cluster)
	if !applicable {
		statusops.CloudUnsealIdentityReady.Remove(cluster)
		return
	}
	if err != nil {
		statusops.CloudUnsealIdentityReady.Apply(cluster, unknownPrerequisite("evaluate cloud KMS unseal identity prerequisites", err))
		return
	}
	recreate, required, err := statusops.EvaluateAzureWorkloadIdentityStatefulSets(ctx, deps.Reader, cluster)
	switch {
	case err != nil:
		statusops.CloudUnsealIdentityReady.Apply(cluster, unknownPrerequisite("inspect OpenBao StatefulSets for the Azure workload identity token projection", err))
	case required:
		statusops.CloudUnsealIdentityReady.Apply(cluster, recreate)
	default:
		statusops.CloudUnsealIdentityReady.Apply(cluster, statusops.ConditionResult{Status: result.Status, Reason: result.Reason, Message: result.Message})
	}
}
