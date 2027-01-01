//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestAdminOpsFinalPatchPreservesUpgradeRequestSiblings(t *testing.T) {
	t.Parallel()
	baseWriter, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	for _, racePatch := range []bool{false, true} {
		timing := "before-read"
		if racePatch {
			timing = "after-read"
		}
		t.Run(timing, func(t *testing.T) {
			cluster := createMinimalCluster(t, newTestNamespace(t), "request-siblings")
			mutateStatus := adminopsstatus.NewMutator(k8sClient, k8sClient)
			require.NoError(t, mutateStatus(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
				obj.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{
					LastHandledRetry: "initial", LastHandledPromote: "initial", LastHandledRollback: "initial",
				}
				return nil
			}, adminops.RespectOwnership))
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Requests: &openbaov1alpha1.UpgradeRequestConfig{
				Retry: "handled",
			}}
			require.NoError(t, k8sClient.Update(ctx, cluster))
			original := cluster.DeepCopy()
			desired := cluster.DeepCopy()
			latest := original.Status.DeepCopy()
			latest.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{
				LastHandledRetry: "latest", LastHandledPromote: "latest", LastHandledRollback: "latest",
			}
			latest.UpgradeRequests.LastHandledRetry = "initial"
			want := latest.DeepCopy()
			want.UpgradeRequests.LastHandledRetry = "handled"
			writeSiblings := func() {
				t.Helper()
				cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{
					Retry: "newer",
				}
				require.NoError(t, k8sClient.Update(ctx, cluster))
				require.NoError(t, mutateStatus(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
					obj.Status.UpgradeRequests = latest.UpgradeRequests.DeepCopy()
					return nil
				}, adminops.RespectOwnership))
			}
			if !racePatch {
				writeSiblings()
			}
			writes, conflicts := 0, 0
			writer := interceptor.NewClient(baseWriter, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					if racePatch && writes == 1 {
						writeSiblings()
					}
					err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					if apierrors.IsConflict(err) {
						conflicts++
					}
					return err
				},
			})
			require.NoError(t, upgrade.CommitIgnoredRetry(ctx, adminopsstatus.NewMutator(k8sClient, writer), desired, original.Status.UpgradeRequests, "handled"))
			stored := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			require.Equal(t, want.UpgradeRequests, stored.Status.UpgradeRequests)
			require.Equal(t, stored.Status.UpgradeRequests, desired.Status.UpgradeRequests)
			require.Equal(t, "newer", upgrade.PendingRetry(stored),
				"acknowledging a captured token must leave newer requests pending")
			if racePatch {
				require.Equal(t, 1, conflicts)
				require.Equal(t, 2, writes)
			} else {
				require.Zero(t, conflicts)
				require.Equal(t, 1, writes)
			}
		})
	}
}

func TestAdminOpsRetryWriteFailures(t *testing.T) {
	baseWriter, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	for _, failReadBack := range []bool{false, true} {
		name := "patch"
		if failReadBack {
			name = "read-back"
		}
		t.Run(name, func(t *testing.T) {
			cluster := createMinimalCluster(t, newTestNamespace(t), "request-failure")
			original := cluster.DeepCopy()
			desired := cluster.DeepCopy()
			writeErr := errors.New("injected status write failure")
			reads := 0
			c := interceptor.NewClient(baseWriter, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if failReadBack && reads == 2 {
						return writeErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if !failReadBack {
						return writeErr
					}
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			})
			err := upgrade.CommitIgnoredRetry(ctx, adminopsstatus.NewMutator(c, c), desired, original.Status.UpgradeRequests, "handled")
			require.ErrorIs(t, err, writeErr)
			stored := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			if failReadBack {
				require.Equal(t, 2, reads)
				require.Equal(t, "handled", stored.Status.UpgradeRequests.LastHandledRetry)
			} else {
				require.Nil(t, stored.Status.UpgradeRequests)
			}
			require.Nil(t, desired.Status.UpgradeRequests, "an error must not invent observed acknowledgement state")
		})
	}
}

func TestAdminOpsPendingUpgradeAcknowledgementSurvivesCheckpoint(t *testing.T) {
	cluster := createMinimalCluster(t, newTestNamespace(t), "request-checkpoint")
	original := cluster.DeepCopy()
	want := original.Status.DeepCopy()
	want.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "handled"}
	mutateStatus := adminopsstatus.NewMutator(k8sClient, k8sClient)
	require.NoError(t, mutateStatus(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		obj.Status.Backup = &openbaov1alpha1.BackupStatus{LastFailureReason: "checkpoint"}
		return nil
	}, adminops.RespectOwnership))
	require.Nil(t, cluster.Status.UpgradeRequests, "checkpoint read-back contains only observed acknowledgements")
	require.NoError(t, upgrade.CommitIgnoredRetry(ctx, mutateStatus, cluster, original.Status.UpgradeRequests, "handled"))
	stored := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
	require.Equal(t, want.UpgradeRequests, stored.Status.UpgradeRequests)
	require.Equal(t, "checkpoint", stored.Status.Backup.LastFailureReason)
}
