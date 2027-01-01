//go:build integration

package rolling

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestRollingCheckpointWrites(t *testing.T) {
	const fromVersion, targetVersion = "2.7.2", "2.7.3"
	live := newRollingTestAPI(t)
	ctx := t.Context()
	newCluster := func(t *testing.T, name string) *api.OpenBaoCluster {
		t.Helper()
		cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: api.OpenBaoClusterSpec{
			Version: targetVersion, Image: "openbao/openbao:" + targetVersion, Replicas: 3, Profile: api.ProfileDevelopment,
			ControllerJWTMode: api.ControllerJWTModeTarget, Storage: api.StorageConfig{Size: "10Gi"},
			InitContainer: &api.InitContainerConfig{Image: "openbao/openbao-init:latest"},
			TLS:           api.TLSConfig{Enabled: true, RotationPeriod: "720h"},
			Upgrade:       &api.UpgradeConfig{Requests: &api.UpgradeRequestConfig{Retry: "retry-a"}},
		}}
		require.NoError(t, live.Create(ctx, cluster))
		cluster.Status.Initialized, cluster.Status.CurrentVersion = true, fromVersion
		cluster.Status.Upgrade = &api.UpgradeProgress{
			ExecutionID: "attempt-a", FromVersion: fromVersion, TargetVersion: targetVersion, CurrentPartition: 3,
		}
		cluster.Status.UpgradeRequests = &api.UpgradeRequestStatus{LastHandledPromote: "keep"}
		return cluster
	}
	for _, change := range []string{"advance", "retire", "receipt"} {
		t.Run(change, func(t *testing.T) {
			cluster := newCluster(t, change)
			cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore"}
			require.NoError(t, live.Status().Update(ctx, cluster))
			// A lock conflict causes the rolling manager to write a failure. Change
			// the checkpoint after its first status read to force a real conflict.
			changed := false
			c := interceptor.NewClient(live, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					require.Equal(t, "status", sub)
					require.IsType(t, &api.OpenBaoCluster{}, obj)
					if !changed {
						changed = true
						current := &api.OpenBaoCluster{}
						require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), current))
						switch change {
						case "advance":
							current.Status.Upgrade.CurrentPartition = 2
							current.Status.Upgrade.CompletedPods = []int32{2}
						case "retire":
							current.Status.Upgrade = nil
						case "receipt":
							current.Status.UpgradeRequests.LastHandledPromote = "newer"
						}
						require.NoError(t, live.Status().Update(ctx, current))
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			recorder := events.NewFakeRecorder(4)
			m := &Manager{client: c, reader: c, recorder: recorder, adminOpsMutator: testAdminOpsMutator(c)}
			_, err := m.Reconcile(ctx, logr.Discard(), cluster)
			require.ErrorContains(t, err, "held by another operation")
			require.True(t, changed)
			expectEventContains(t, recorder, upgrade.ReasonOperationLockBlocked)
			got := &api.OpenBaoCluster{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), got))
			switch change {
			case "advance":
				require.EqualValues(t, 2, got.Status.Upgrade.CurrentPartition)
				require.Equal(t, []int32{2}, got.Status.Upgrade.CompletedPods)
				require.Nil(t, got.Status.Upgrade.Failure)
			case "retire":
				require.Nil(t, got.Status.Upgrade)
			case "receipt":
				require.NotNil(t, got.Status.Upgrade.Failure)
				require.Equal(t, "newer", got.Status.UpgradeRequests.LastHandledPromote)
				expectEventContains(t, recorder, upgrade.ReasonUpgradeFailed)
			}
			require.Empty(t, recorder.Events)
		})
	}

	const lostReadBack = "read-back"
	for _, tc := range []struct {
		loss   string
		replay bool
		report bool
	}{
		{loss: lostReadBack, report: true},
		{loss: "patch-response", report: true},
		{loss: "replay", replay: true, report: true},
		{loss: "replay-changed", replay: true},
		{loss: "unconfirmed"},
		{loss: "superseded"},
		{loss: "replaced"},
		{loss: "different-failure"},
		{loss: "rejected"},
	} {
		loss := tc.loss
		t.Run(loss, func(t *testing.T) {
			cluster := newCluster(t, "failure-"+loss)
			cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "restore"}
			cluster.Status.UpgradeRequests.LastHandledRetry = "retry-a"
			require.NoError(t, live.Status().Update(ctx, cluster))
			attempted := false
			reads := 0
			c := interceptor.NewClient(live, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					require.Equal(t, "status", sub)
					require.IsType(t, &api.OpenBaoCluster{}, obj)
					require.False(t, attempted, "an ambiguous write must not be repeated")
					if loss == "rejected" {
						attempted = true
						return apierrors.NewBadRequest("rejected failure checkpoint")
					}
					if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					attempted = true
					if loss == lostReadBack {
						return nil
					}
					if tc.replay {
						// Model the conflict client-go returns when it replays the saved
						// patch with its original resource version after Retry-After.
						resource := api.GroupVersion.WithResource("openbaoclusters").GroupResource()
						return apierrors.NewConflict(resource, cluster.Name, errors.New("stale resource version"))
					}
					if loss == "superseded" {
						current := &api.OpenBaoCluster{}
						require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), current))
						current.Status.Upgrade.ExecutionID = "attempt-b"
						require.NoError(t, live.Status().Update(ctx, current))
					}
					return io.ErrUnexpectedEOF
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if current, ok := obj.(*api.OpenBaoCluster); ok && attempted {
						reads++
						switch loss {
						case lostReadBack, "unconfirmed":
							return errors.New("lost read-back")
						case "replaced":
							current.UID += "-replacement"
						case "different-failure", "replay-changed":
							current.Status.Upgrade.Failure.Message = "another failure"
						}
					}
					return nil
				},
			})
			recorder := events.NewFakeRecorder(4)
			m := &Manager{client: c, reader: c, recorder: recorder, adminOpsMutator: testAdminOpsMutator(c)}
			_, err := m.Reconcile(ctx, logr.Discard(), cluster)
			require.ErrorContains(t, err, "held by another operation")
			require.True(t, attempted)
			got := &api.OpenBaoCluster{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), got))
			expectEventContains(t, recorder, upgrade.ReasonOperationLockBlocked)
			if loss == "rejected" {
				require.Nil(t, got.Status.Upgrade.Failure)
				require.Zero(t, reads)
				require.Empty(t, recorder.Events)
				return
			}
			require.NotNil(t, got.Status.Upgrade.Failure)
			if tc.report {
				expectEventContains(t, recorder, upgrade.ReasonUpgradeFailed)
			}
			require.Empty(t, recorder.Events)
			require.Equal(t, 1, reads)
			_, err = m.Reconcile(ctx, logr.Discard(), got)
			require.NoError(t, err)
			require.Empty(t, recorder.Events)
		})
	}

	t.Run("superseded retry receipt", func(t *testing.T) {
		cluster := newCluster(t, "superseded")
		cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
		seedUpgradeStatus(t, live, cluster)
		original := cluster.Status.Upgrade.DeepCopy()
		// Record another receipt after the first read. The status write must
		// conflict, then recheck the receipt before it clears the failure.
		changed := false
		c := interceptor.NewClient(live, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if !changed {
					changed = true
					return testAdminOpsMutator(live)(ctx, cluster.DeepCopy(), func(current *api.OpenBaoCluster) error {
						require.NoError(t, upgrade.RecordRetry(current.Status.UpgradeRequests, &current.Status, "retry-b"))
						return nil
					}, adminops.RespectOwnership)
				}
				return nil
			},
		})
		m := &Manager{adminOpsMutator: testAdminOpsMutator(c)}
		err := m.commitProgress(ctx, cluster, func(live *api.OpenBaoCluster) error {
			return acceptRetry(cluster, live, "retry-a", "new-attempt", attemptInputs(cluster, 3))
		})
		require.True(t, changed)
		got := &api.OpenBaoCluster{}
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), got))
		require.NotNil(t, got.Status.UpgradeRequests)
		require.Equal(t, "retry-b", got.Status.UpgradeRequests.LastHandledRetry)
		require.Equal(t, original, got.Status.Upgrade)
		require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	})

	for _, name := range []string{string(upgradeRetry), "retirement"} {
		t.Run(name, func(t *testing.T) {
			cluster := newCluster(t, name)
			retrying := name == string(upgradeRetry)
			now := metav1.Now()
			if retrying {
				cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
				cluster.Status.Upgrade.LastStepDownTime = &now
			} else {
				cluster.Status.Upgrade.CompletedAt = &now
				cluster.Status.Upgrade.CurrentPartition = 0
				cluster.Status.CurrentVersion = cluster.Spec.Version
			}
			// Omitting fields from an apply cannot remove a different writer's values.
			require.NoError(t, live.Status().Update(ctx, cluster, client.FieldOwner("earlier-writer")))
			m := &Manager{client: live, reader: live, adminOpsMutator: testAdminOpsMutator(live)}
			if retrying {
				require.NoError(t, m.commitProgress(ctx, cluster, func(live *api.OpenBaoCluster) error {
					return acceptRetry(cluster, live, "retry-a", "new-attempt", attemptInputs(cluster, 3))
				}))
			} else {
				require.NoError(t, m.clearRetiredUpgrade(ctx, cluster))
			}
			// The next ordinary AdminOps apply must preserve the committed transition.
			require.NoError(t, m.adminOpsMutator(ctx, cluster, func(obj *api.OpenBaoCluster) error {
				obj.Status.UpgradeRequests.LastHandledRollback = "next"
				return nil
			}, adminops.RespectOwnership))
			require.Equal(t, "keep", cluster.Status.UpgradeRequests.LastHandledPromote)
			require.Equal(t, "next", cluster.Status.UpgradeRequests.LastHandledRollback)
			if retrying {
				require.NotNil(t, cluster.Status.Upgrade)
				require.NotEqual(t, "attempt-a", cluster.Status.Upgrade.ExecutionID)
				require.Nil(t, cluster.Status.Upgrade.Failure)
				require.Nil(t, cluster.Status.Upgrade.LastStepDownTime)
				require.Equal(t, "retry-a", cluster.Status.UpgradeRequests.LastHandledRetry)
			} else {
				require.Nil(t, cluster.Status.Upgrade)
			}
		})
	}
}
