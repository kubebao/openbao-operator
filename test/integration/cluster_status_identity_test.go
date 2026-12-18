//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func replaceStatusTarget(t *testing.T, observed *api.OpenBaoCluster) *api.OpenBaoCluster {
	t.Helper()
	require.NoError(t, k8sClient.Delete(ctx, observed.DeepCopy(), client.Preconditions{UID: &observed.UID}))
	next := createMinimalCluster(t, observed.Namespace, observed.Name)
	require.NotEqual(t, observed.UID, next.UID)
	require.Equal(t, observed.Generation, next.Generation)
	updateClusterStatus(t, next, func(s *api.OpenBaoClusterStatus) {
		s.Backup = &api.BackupStatus{SuccessfulBackups: 7}
	})
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(next), next))
	return next
}

func TestAdminOpsRejectsReplacedStatusTarget(t *testing.T) {
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	for _, path := range []string{"acknowledgement", "manager"} {
		for _, timing := range []string{"before read", "before apply", "after apply"} {
			t.Run(path+"/"+timing, func(t *testing.T) {
				original := createMinimalCluster(t, newTestNamespace(t), "adminops")
				caller := original.DeepCopy()
				var next *api.OpenBaoCluster
				if timing == "before read" {
					next = replaceStatusTarget(t, original)
				}
				applies := 0
				writer := interceptor.NewClient(base, interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, sub string,
						obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption,
					) error {
						applies++
						if applies == 1 && timing == "before apply" {
							next = replaceStatusTarget(t, original)
						}
						err := c.SubResource(sub).Apply(ctx, obj, opts...)
						if applies == 1 && timing == "after apply" {
							require.NoError(t, err)
							next = replaceStatusTarget(t, original)
						}
						return err
					},
				})
				var writeErr error
				switch path {
				case "acknowledgement":
					writeErr = app.PatchAdminOpsOwnedFieldsWithReader(ctx, k8sClient, writer, logr.Discard(),
						original, caller, upgrade.RequestAcknowledgements{Promote: "first"}, "test")
				case "manager":
					writeErr = adminopsstatus.MutateWithReader(ctx, k8sClient, writer, caller, func(obj *api.OpenBaoCluster) error {
						obj.Status.Backup = &api.BackupStatus{SuccessfulBackups: 9}
						return nil
					}, adminops.ForceOwnershipOnConflict)
				}
				require.NotNil(t, next)
				require.ErrorContains(t, writeErr, "UID changed")
				require.Equal(t, original, caller, "do not copy a successor's version or status into the caller")
				if timing == "before read" {
					require.Zero(t, applies)
				} else {
					require.Equal(t, 1, applies)
				}
				assertStatusTargetUnchanged(t, next)
			})
		}
	}
}

func assertStatusTargetUnchanged(t *testing.T, expected *api.OpenBaoCluster) {
	t.Helper()
	var got api.OpenBaoCluster
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(expected), &got))
	require.Equal(t, expected.UID, got.UID)
	require.Equal(t, expected.ResourceVersion, got.ResourceVersion)
	require.Equal(t, expected.Status, got.Status)
}

func TestAdminOpsRetriesOnSameCluster(t *testing.T) {
	cluster := createMinimalCluster(t, newTestNamespace(t), "adminops-retry")
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	applies := 0
	writer := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string,
			obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption,
		) error {
			applies++
			if applies == 1 {
				err := adminopsstatus.MutateWithReader(ctx, base, base, cluster.DeepCopy(), func(other *api.OpenBaoCluster) error {
					other.Status.Backup = &api.BackupStatus{SuccessfulBackups: 7}
					return nil
				}, adminops.RespectOwnership)
				require.NoError(t, err)
			}
			err := c.SubResource(sub).Apply(ctx, obj, opts...)
			if applies == 1 {
				require.True(t, apierrors.IsConflict(err), "expected a resource version conflict, got %v", err)
			}
			return err
		},
	})
	err = adminopsstatus.MutateWithReader(ctx, base, writer, cluster, func(current *api.OpenBaoCluster) error {
		if current.Status.Backup == nil {
			current.Status.Backup = &api.BackupStatus{}
		}
		current.Status.Backup.SuccessfulBackups++
		return nil
	}, adminops.RespectOwnership)
	require.NoError(t, err)
	require.Equal(t, 2, applies)
	require.EqualValues(t, 8, cluster.Status.Backup.SuccessfulBackups)
	assertStatusTargetUnchanged(t, cluster)
}
