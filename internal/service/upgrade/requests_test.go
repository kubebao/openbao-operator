package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestUpgradeRequestHelpers(t *testing.T) {
	t.Parallel()
	want := openbaov1alpha1.UpgradeRequestConfig{Retry: "retry-1", Promote: "promote-1", Rollback: "rollback-1"}
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Requests: &openbaov1alpha1.UpgradeRequestConfig{
		Retry: " retry-1 ", Promote: " promote-1 ", Rollback: " rollback-1 ",
	}}
	require.Equal(t, want, Requests(cluster))
	require.Equal(t, want, PendingRequests(cluster))
	MarkRetryRequestHandled(&cluster.Status, "retry-1")
	require.Equal(t, openbaov1alpha1.UpgradeRequestConfig{Promote: "promote-1", Rollback: "rollback-1"}, PendingRequests(cluster))
	MarkPromoteRequestHandled(&cluster.Status, "promote-1")
	MarkRollbackRequestHandled(&cluster.Status, "rollback-1")
	require.Zero(t, PendingRequests(cluster))
	require.Equal(t, want, Requests(cluster), "a retry replay must still see the configured value")
}

func TestUpgradeRequestHelpers_NilSafe(t *testing.T) {
	t.Parallel()
	require.Zero(t, Requests(nil))
	require.Zero(t, PendingRequests(nil))
	status := &openbaov1alpha1.OpenBaoClusterStatus{}
	MarkRetryRequestHandled(status, "retry")
	MarkPromoteRequestHandled(status, "promote")
	MarkRollbackRequestHandled(status, "rollback")
	require.NotNil(t, status.UpgradeRequests)
}
