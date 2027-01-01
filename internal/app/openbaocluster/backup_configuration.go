package openbaocluster

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

// EvaluateBackupConfiguration returns the backup prerequisites visible to users.
func EvaluateBackupConfiguration(
	ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster,
) (statusops.ConditionResult, error) {
	readiness, err := workloadidentity.EvaluateBackupReadiness(ctx, reader, cluster)
	if err != nil {
		return statusops.ConditionResult{}, err
	}

	return statusops.ConditionResult{
		Status:  readiness.Status,
		Reason:  readiness.Reason,
		Message: readiness.Message,
	}, nil
}
