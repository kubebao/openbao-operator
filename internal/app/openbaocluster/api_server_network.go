package openbaocluster

import (
	"context"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	networkingmanager "github.com/kubebao/openbao-operator/internal/service/networking"
)

// EvaluateAPIServerNetwork evaluates the operator-known Kubernetes API egress
// contract for operator-managed NetworkPolicies.
func EvaluateAPIServerNetwork(
	ctx context.Context,
	deps StatusIntegrationDependencies,
	cluster *openbaov1alpha1.OpenBaoCluster,
) statusops.ConditionResult {
	manager := networkingmanager.NewManagerWithReader(
		deps.Client,
		deps.APIReader,
		deps.Scheme,
		deps.OperatorNamespace,
		deps.Platform,
	)

	readiness := manager.EvaluateAPIServerNetworkReadiness(ctx, logr.Discard(), cluster)
	return statusops.ConditionResult(readiness)
}
