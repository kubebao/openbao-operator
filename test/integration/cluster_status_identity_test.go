//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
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

func TestClusterStatusProjectionConflict(t *testing.T) {
	const replace = "replacement"
	const backup = "concurrent backup"
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	for _, owner := range []string{"workload", "status"} {
		for _, tc := range []struct {
			name        string
			edits       []string
			wantApplies int
			wantError   string
		}{
			{"none", nil, 1, ""},
			{replace, []string{replace}, 1, "UID changed"},
			{"pause", []string{"pause"}, 1, "generation changed"},
			{backup, []string{backup}, 2, ""},
			{"replacement on retry", []string{backup, replace}, 2, "UID changed"},
		} {
			t.Run(owner+"/"+tc.name, func(t *testing.T) {
				observed := createMinimalCluster(t, newTestNamespace(t), "projection")
				live := observed.DeepCopy()
				applies := 0
				writer := interceptor.NewClient(base, interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						t.Fatal("retry must use the direct reader")
						return nil
					},
					SubResourceApply: func(ctx context.Context, c client.Client, sub string,
						obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption,
					) error {
						applies++
						if applies <= len(tc.edits) {
							switch tc.edits[applies-1] {
							case replace:
								live = replaceStatusTarget(t, observed)
							case "pause":
								live.Spec.Paused = true
								require.NoError(t, k8sClient.Update(ctx, live))
							case backup:
								updateClusterStatus(t, live, func(s *api.OpenBaoClusterStatus) {
									s.Backup = &api.BackupStatus{SuccessfulBackups: 7}
								})
							}
						}
						return c.SubResource(sub).Apply(ctx, obj, opts...)
					},
				})
				desired := observed.DeepCopy()
				var writeErr error
				if owner == "workload" {
					a := app.NewApplications(app.ApplicationsConfig{
						Client: writer, APIReader: k8sClient, WorkloadPolicy: app.DefaultWorkloadResultPolicy(),
					})
					desired.Status.Initialized = true
					_, writeErr = a.ReconcileWorkload(ctx, logr.Discard(), observed, desired, nil)
				} else {
					desired.Status.ReadyReplicas = 1
					writeErr = app.PatchStatusOwnedFields(ctx, k8sClient, writer, desired)
				}
				require.Equal(t, tc.wantApplies, applies)
				if tc.wantError != "" {
					require.ErrorContains(t, writeErr, tc.wantError)
					assertStatusTargetUnchanged(t, live)
					return
				}
				require.NoError(t, writeErr)
				var got api.OpenBaoCluster
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(observed), &got))
				require.Equal(t, observed.UID, got.UID)
				if tc.name == backup {
					require.NotNil(t, got.Status.Backup)
					require.EqualValues(t, 7, got.Status.Backup.SuccessfulBackups)
				}
				if owner == "workload" {
					require.True(t, got.Status.Initialized)
				} else {
					require.EqualValues(t, 1, got.Status.ReadyReplicas)
				}
			})
		}
	}
}
