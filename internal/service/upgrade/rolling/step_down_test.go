package rolling

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func TestStepDownPermissionRequiresDurableDeadline(t *testing.T) {
	c := retryExecutionCluster()
	c.Status.Upgrade.Failure = nil
	require.ErrorIs(t, permitStepDown(testLogger(), c, "execution-2"), portworkload.ErrVoterRolloutWaiting)
	started := c.Status.Upgrade.LastStepDownTime.DeepCopy()
	require.NotNil(t, started)
	require.NoError(t, permitStepDown(testLogger(), c, "execution-2"))
	require.Equal(t, started, c.Status.Upgrade.LastStepDownTime)
	c.Status.Upgrade.LastStepDownTime = ptr.To(metav1.NewTime(time.Now().Add(-2 * upgrade.DefaultStepDownTimeout)))
	require.ErrorContains(t, permitStepDown(testLogger(), c, "execution-2"), "step-down timeout")
	require.Equal(t, upgrade.ReasonStepDownTimeout, c.Status.Upgrade.Failure.Reason)
}

func heldUpgradeLock() *api.OperationLockStatus {
	return &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
}

func retryExecutionCluster() *api.OpenBaoCluster {
	started := metav1.NewTime(time.Now().Add(-time.Minute))
	return &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: "default", UID: "cluster-uid"},
		Spec: api.OpenBaoClusterSpec{Version: "2.6.2", Upgrade: &api.UpgradeConfig{
			Requests: &api.UpgradeRequestConfig{Retry: "retry-2"},
		}},
		Status: api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{
			ExecutionID: "attempt-1", FromVersion: "2.5.5", TargetVersion: "2.6.2", StartedAt: &started, CurrentPartition: 3,
			Failure: &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
		}},
	}
}
