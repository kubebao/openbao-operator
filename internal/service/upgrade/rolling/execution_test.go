package rolling

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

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

func TestRollingRetryIdentityIsAtomicAndIdempotent(t *testing.T) {
	for _, newerAttempt := range []bool{false, true} {
		t.Run(map[bool]string{false: "duplicate request", true: "changed attempt"}[newerAttempt], func(t *testing.T) {
			cluster := retryExecutionCluster()
			c := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
				WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, c, cluster)
			stale := cluster.DeepCopy()
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			if newerAttempt {
				require.NoError(t, m.adminOpsMutator(t.Context(), cluster, func(obj *api.OpenBaoCluster) error {
					obj.Status.Upgrade.ExecutionID = "newer-attempt"
					return nil
				}, adminops.RespectOwnership))
				require.ErrorIs(t, m.patchRetryStatus(t.Context(), stale, "retry-2", stale.Spec.Replicas), operatorerrors.ErrTransientKubernetesAPI)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				require.Equal(t, "newer-attempt", cluster.Status.Upgrade.ExecutionID)
				require.NotEmpty(t, upgrade.PendingRetry(cluster))
				return
			}
			require.NoError(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas))
			accepted := cluster.Status.Upgrade.ExecutionID
			require.NotEmpty(t, accepted)
			require.NotEqual(t, "attempt-1", accepted)
			require.Nil(t, cluster.Status.Upgrade.Failure)
			require.NoError(t, m.patchRetryStatus(t.Context(), stale, "retry-2", stale.Spec.Replicas))
			require.Equal(t, accepted, stale.Status.Upgrade.ExecutionID, "a repeated acknowledgement must not rotate identity")
		})
	}
}

func TestRollingRetryRejectsStaleInputs(t *testing.T) {
	t.Parallel()

	cluster := retryExecutionCluster()
	cluster.Generation = 2
	cluster.Status.Upgrade.CurrentPartition = 2
	c := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
		WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	seedUpgradeStatus(t, c, cluster)
	m := &Manager{adminOpsMutator: testAdminOpsMutator(c)}
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"generation": func(old *api.OpenBaoCluster) { old.Generation-- },
		"request":    func(old *api.OpenBaoCluster) { old.Spec.Upgrade.Requests.Retry = "earlier" },
		"failure":    func(old *api.OpenBaoCluster) { old.Status.Upgrade.Failure.Message = "earlier" },
		"partition":  func(old *api.OpenBaoCluster) { old.Status.Upgrade.CurrentPartition++ },
	} {
		t.Run(name, func(t *testing.T) {
			old := cluster.DeepCopy()
			change(old)
			err := m.patchRetryStatus(t.Context(), old, upgrade.RetryRequest(old), old.Spec.Replicas)
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			stored := &api.OpenBaoCluster{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), stored))
			require.Equal(t, cluster.Status, stored.Status)
		})
	}
}

func TestRollingRetryIdentityWriteFailures(t *testing.T) {
	for _, readBackFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "patch", true: "read-back"}[readBackFailure], func(t *testing.T) {
			cluster := retryExecutionCluster()
			base := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
				WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, base, cluster)
			writeErr := errors.New("injected retry checkpoint failure")
			applied := false
			c := interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if !readBackFailure {
						return writeErr
					}
					err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					applied = err == nil
					return err
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if applied {
						return writeErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			require.ErrorIs(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas), writeErr)
			require.Equal(t, "attempt-1", cluster.Status.Upgrade.ExecutionID)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			if !readBackFailure {
				require.Equal(t, "attempt-1", cluster.Status.Upgrade.ExecutionID)
				require.NotEmpty(t, upgrade.PendingRetry(cluster))
				require.NotNil(t, cluster.Status.Upgrade.Failure)
				return
			}
			accepted := cluster.Status.Upgrade.ExecutionID
			require.NotEqual(t, "attempt-1", accepted)
			require.Empty(t, upgrade.PendingRetry(cluster))
			m = &Manager{client: base, reader: base, adminOpsMutator: testAdminOpsMutator(base)}
			require.NoError(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas))
			require.Equal(t, accepted, cluster.Status.Upgrade.ExecutionID)
		})
	}
}

const revisedUpgradeTarget = "2.7.1"

func TestRetargetKeepsStartedAttempts(t *testing.T) {
	cluster := retryExecutionCluster()
	cluster.Spec.Version = revisedUpgradeTarget
	for _, checkpoint := range []api.UpgradeProgress{
		{ExecutionID: "attempt-1"}, {StartedAt: cluster.Status.Upgrade.StartedAt}, {CompletedPods: []int32{2}}, {LastStepDownTime: cluster.Status.Upgrade.StartedAt},
	} {
		checkpoint.TargetVersion = "2.6.2"
		cluster.Status.Upgrade = &checkpoint
		require.Equal(t, upgradeHoldTarget, decideUpgrade(cluster).action)
		checkpoint.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
		require.Equal(t, upgradeWaitForRetry, decideUpgrade(cluster).action)
	}
}

func TestRollingExecutionIdentityPersistsAcrossRestartAndChangesForNewUpgrade(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(false)
	c := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
		WithObjects(append(objects, cluster)...).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	newManager := func() *Manager { return &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)} }
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, ""))
	first := cluster.Status.Upgrade.ExecutionID
	require.NotEmpty(t, first)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, ""))
	require.Equal(t, first, cluster.Status.Upgrade.ExecutionID)
	require.NoError(t, newManager().recordUpgradeCompletion(t.Context(), cluster, cluster.Status.Upgrade))
	original := cluster.DeepCopy()
	cluster.Status.CurrentVersion = cluster.Status.Upgrade.TargetVersion
	require.NoError(t, c.Status().Patch(t.Context(), cluster, client.MergeFrom(original)))
	require.NoError(t, newManager().clearRetiredUpgrade(t.Context(), cluster))
	cluster.Spec.Version = "2.6.3"
	require.NoError(t, c.Update(t.Context(), cluster))
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, ""))
	require.NotEqual(t, first, cluster.Status.Upgrade.ExecutionID)
}
