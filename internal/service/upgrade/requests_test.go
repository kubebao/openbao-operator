package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRetryReceipt(t *testing.T) {
	t.Parallel()
	require.Empty(t, RetryRequest(nil))
	require.Empty(t, PendingRetry(nil))
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	require.Empty(t, PendingRetry(cluster))
	require.NoError(t, RecordRetry(nil, &cluster.Status, " "))
	require.Nil(t, cluster.Status.UpgradeRequests)
	require.NoError(t, RecordRetry(nil, &cluster.Status, " first "))
	require.Equal(t, "first", cluster.Status.UpgradeRequests.LastHandledRetry)
	require.NoError(t, RecordRetry(nil, &cluster.Status, "first"))
	require.ErrorContains(t, RecordRetry(nil, &cluster.Status, "stale"), "acknowledgement changed")
	require.Equal(t, "first", cluster.Status.UpgradeRequests.LastHandledRetry)
	require.NoError(t, RecordRetry(cluster.Status.UpgradeRequests.DeepCopy(), &cluster.Status, " second "))
	require.Equal(t, "second", cluster.Status.UpgradeRequests.LastHandledRetry)
}
