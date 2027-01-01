package rolling

import (
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

var errSnapshotPending = errors.New("waiting for pre-upgrade snapshot")

func acceptRetry(cluster, obj *openbaov1alpha1.OpenBaoCluster, retryRequest, executionID string, inputs openbaov1alpha1.RollingUpgradeInputs) error {
	expected := cluster.Status.Upgrade
	current := obj.Status.Upgrade
	if current == nil || current.CompletedAt != nil || current.TargetVersion != expected.TargetVersion ||
		obj.Spec.Version != expected.TargetVersion || obj.Generation != cluster.Generation ||
		upgrade.RetryRequest(obj) != retryRequest {
		return rollingAttemptChanged()
	}
	if retryAcknowledged(obj, retryRequest) {
		return nil
	}
	if !upgrade.UpgradeFailed(expected) || !equality.Semantic.DeepEqual(current, expected) {
		return rollingAttemptChanged()
	}
	if err := upgrade.RecordRetry(cluster.Status.UpgradeRequests, &obj.Status, retryRequest); err != nil {
		return rollingAttemptChanged()
	}
	clearUpgradeFailureForRetry(obj)
	bindAttempt(obj, executionID, inputs)
	return nil
}

func retryAcknowledged(cluster *openbaov1alpha1.OpenBaoCluster, request string) bool {
	return cluster.Status.UpgradeRequests != nil && cluster.Status.UpgradeRequests.LastHandledRetry == request
}

func clearUpgradeFailureForRetry(cluster *openbaov1alpha1.OpenBaoCluster) {
	if cluster == nil || cluster.Status.Upgrade == nil {
		return
	}

	now := metav1.Now()
	cluster.Status.Upgrade.Failure = nil
	cluster.Status.Upgrade.LastStepDownTime = nil
	cluster.Status.Upgrade.StartedAt = &now
}
