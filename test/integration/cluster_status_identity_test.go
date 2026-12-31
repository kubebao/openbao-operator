//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"strings"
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
	t.Parallel()
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sScheme})
	require.NoError(t, err)
	for _, path := range []string{"acknowledgement", "manager"} {
		for _, timing := range []string{"before read", "before write", "after write"} {
			t.Run(path+"/"+timing, func(t *testing.T) {
				original := createMinimalCluster(t, newTestNamespace(t), "adminops")
				caller := original.DeepCopy()
				var next *api.OpenBaoCluster
				if timing == "before read" {
					next = replaceStatusTarget(t, original)
				}
				writes := 0
				writer := interceptor.NewClient(base, onAdminOpsWrite(t, func(write func() error) error {
					writes++
					if writes == 1 && timing == "before write" {
						next = replaceStatusTarget(t, original)
					}
					err := write()
					if writes == 1 && timing == "after write" {
						require.NoError(t, err)
						next = replaceStatusTarget(t, original)
					}
					return err
				}))
				var writeErr error
				switch path {
				case "acknowledgement":
					writeErr = upgrade.CommitIgnoredRetry(ctx, adminopsstatus.NewMutator(k8sClient, writer), caller, original.Status.UpgradeRequests, "first")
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
					require.Zero(t, writes)
				} else {
					require.Equal(t, 1, writes)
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
	t.Parallel()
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
					desired.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "new"}
					_, writeErr = a.StartPass().ReconcileWorkload(ctx, logr.Discard(), observed, desired, nil)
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
					require.NotNil(t, got.Status.Workload)
					require.Equal(t, "new", got.Status.Workload.PolicyRevision)
				} else {
					require.EqualValues(t, 1, got.Status.ReadyReplicas)
				}
			})
		}
	}
}

func TestWorkloadInitializationConflict(t *testing.T) {
	t.Parallel()
	// Create both legacy clusters before installing the admission policy.
	// New clusters must use Target, which requires self-init.
	c, scheme, config := startIsolatedEnv(t, isolatedEnvOptions{
		crdDirs: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	})
	base, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ns := createNamespace(t, ctx, c)
	native := newMinimalClusterObj(ns, "native")
	native.Spec.ControllerJWTMode = api.ControllerJWTModeShared
	manual := native.DeepCopy()
	manual.Name = "manual"
	manual.Spec.SelfInit = nil
	require.NoError(t, c.Create(ctx, native))
	require.NoError(t, c.Create(ctx, manual))
	installControllerJWTAdmission(t, c, ns)

	for _, observed := range []*api.OpenBaoCluster{native, manual} {
		t.Run(observed.Name, func(t *testing.T) {
			selfInit := observed.Spec.SelfInit != nil
			confirmed := observed.DeepCopy()
			confirmed.Status.Initialized = true
			confirmed.Status.SelfInitialized = selfInit
			confirmed.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "stale"}

			edited := observed.DeepCopy()
			if selfInit {
				edited.Spec.SelfInit = nil
			} else {
				edited.Spec.Paused = true
			}
			require.NoError(t, c.Update(ctx, edited))
			require.NotEqual(t, observed.Generation, edited.Generation)
			current := edited.DeepCopy()
			current.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "live"}
			patch := func(before, after *api.OpenBaoCluster) {
				t.Helper()
				require.NoError(t, app.PatchWorkloadOwnedFields(ctx, c, c, logr.Discard(), before, after, "test"))
			}
			assertInitialized := func(revision string) {
				t.Helper()
				var got api.OpenBaoCluster
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(edited), &got))
				require.True(t, got.Status.Initialized)
				require.Equal(t, selfInit, got.Status.SelfInitialized)
				require.NotNil(t, got.Status.Workload)
				require.Equal(t, revision, got.Status.Workload.PolicyRevision)
			}
			patch(edited, current)
			// Observe the policy update before the competing confirmation.
			// The next pass may then update progress if only the flags change.
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(edited), edited))

			// The first apply conflicts with the edit. The confirmation must
			// survive a temporary failure of the subsequent direct read.
			reads := 0
			reader := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption,
				) error {
					reads++
					if reads == 1 {
						return apierrors.NewServiceUnavailable("temporary refresh failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			require.NoError(t, app.PatchWorkloadOwnedFields(ctx, reader, c, logr.Discard(), observed, confirmed, "test"))
			require.Equal(t, 2, reads)
			assertInitialized("live")

			// A pass started after the edit but before confirmation must not
			// clear the flags by omitting them from the same manager's apply.
			current.Status.Workload.PolicyRevision = "later"
			patch(edited, current)
			assertInitialized("later")

			// A later spec can retire input even on a cluster initialized by
			// the operator. A stale pass must not change the recorded mode.
			competing := confirmed.DeepCopy()
			competing.Status.SelfInitialized = !selfInit
			patch(observed, competing)
			assertInitialized("later")
			patch(edited, competing)
			assertInitialized("later")
		})
	}
}

func TestWorkloadProgressConflict(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		name := "stale-error"
		if confirm {
			name = "new-confirmation"
		}
		t.Run(name, func(t *testing.T) {
			before := createMinimalCluster(t, newTestNamespace(t), name)
			live := before.DeepCopy()
			live.Status.Initialized = !confirm
			live.Status.Workload = &api.WorkloadControllerStatus{
				PolicyRevision: "verified",
				PolicyReconciliation: &api.PolicyReconciliationStatus{
					Revisions: map[string]string{"backup": "verified"},
				},
			}
			patch := func(next *api.OpenBaoCluster) error {
				return app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, next, "test")
			}
			require.NoError(t, patch(live))

			// A stale pass skips policy reconciliation. Only its new
			// initialization confirmation can survive the conflict.
			stale := before.DeepCopy()
			stale.Status.Initialized = confirm
			stale.Status.SelfInitialized = confirm
			stale.Status.Workload = &api.WorkloadControllerStatus{
				LastError: &api.ControllerErrorStatus{Reason: "InfrastructureError"},
			}
			err := patch(stale)
			var stored api.OpenBaoCluster
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(before), &stored))
			require.Equal(t, before.Generation, stored.Generation)
			require.True(t, stored.Status.Initialized)
			require.Equal(t, confirm, stored.Status.SelfInitialized)
			require.Equal(t, live.Status.Workload, stored.Status.Workload)
			if confirm {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "workload status changed")
			}
		})
	}
}

// A stale pass can compute the same progress as the previous reconcile.
// Repeating that result must succeed without clearing initialization.
func TestWorkloadProgressReplay(t *testing.T) {
	before := createMinimalCluster(t, newTestNamespace(t), "progress-replay")
	live := before.DeepCopy()
	live.Status.Initialized = true
	live.Status.Workload = &api.WorkloadControllerStatus{PolicyRevision: "verified"}
	patch := func(next *api.OpenBaoCluster) error {
		return app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, next, "test")
	}
	require.NoError(t, patch(live))
	replay := before.DeepCopy()
	replay.Status.Workload = live.Status.Workload.DeepCopy()
	require.NoError(t, patch(replay))
	var stored api.OpenBaoCluster
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(before), &stored))
	require.True(t, stored.Status.Initialized)
	require.Equal(t, live.Status.Workload, stored.Status.Workload)
}

// Installation changes can be the only workload status update in a pass.
// Replaying a different proof must not undo the newer grant or another
// controller's checkpoint, even when the pass also confirms initialization.
func TestWorkloadInstallationConflict(t *testing.T) {
	original := createMinimalCluster(t, newTestNamespace(t), "installed")
	key := client.ObjectKeyFromObject(original)
	reload := func() *api.OpenBaoCluster {
		t.Helper()
		var result api.OpenBaoCluster
		require.NoError(t, k8sClient.Get(ctx, key, &result))
		return &result
	}
	patch := func(before *api.OpenBaoCluster, grant string, initialized bool) error {
		next := before.DeepCopy()
		next.Status.SetInstalledNetworkGrants([]string{"v1:" + strings.Repeat(grant, 64)})
		next.Status.Initialized = initialized
		return app.PatchWorkloadOwnedFields(ctx, k8sClient, k8sClient, logr.Discard(), before, next, "test")
	}
	require.NoError(t, patch(original, "a", false))
	first := reload()
	require.Equal(t, []string{"v1:" + strings.Repeat("a", 64)}, first.Status.InstalledNetworkGrants())
	require.NoError(t, patch(first, "b", false))
	require.NoError(t, patch(first, "b", false))
	require.ErrorContains(t, patch(first, "c", false), "workload status changed")

	pool := &api.VoterPoolIdentity{Revision: "", ControllerRevision: "bao-initial"}
	current := reload()
	require.NoError(t, adminopsstatus.MutateWithReader(ctx, k8sClient, k8sClient, current, func(c *api.OpenBaoCluster) error {
		c.Status.SetServingVoters(pool)
		return nil
	}, adminops.RespectOwnership))
	require.NoError(t, patch(first, "c", true))
	live := reload()
	require.True(t, live.Status.Initialized)
	require.Equal(t, []string{"v1:" + strings.Repeat("b", 64)}, live.Status.InstalledNetworkGrants())
	require.NoError(t, patch(live, "d", true))
	live = reload()
	require.Equal(t, []string{"v1:" + strings.Repeat("d", 64)}, live.Status.InstalledNetworkGrants())
	require.Equal(t, pool, live.Status.ServingVoters(), "workload publication must preserve the original serving pool")
	promoted := &api.VoterPoolIdentity{Revision: "promoted"}
	require.NoError(t, adminopsstatus.MutateWithReader(ctx, k8sClient, k8sClient, live, func(c *api.OpenBaoCluster) error {
		c.Status.SetServingVoters(promoted)
		return nil
	}, adminops.RespectOwnership))
	require.Equal(t, promoted, reload().Status.ServingVoters(), "registration must replace the original selector")
}

func TestObservedReaderCountsSurviveApply(t *testing.T) {
	cluster := createMinimalCluster(t, newTestNamespace(t), "observe-readers")
	key := client.ObjectKeyFromObject(cluster)
	operator := newControllerClient(t)
	apply := func(readers *api.ReadReplicaStatus) {
		t.Helper()
		cluster.Status.ReadReplicas = readers
		cluster.Status.ObservedGeneration = cluster.Generation
		require.NoError(t, app.PatchStatusOwnedFields(ctx, operator, operator, cluster))
		cluster = &api.OpenBaoCluster{}
		require.NoError(t, operator.Get(ctx, key, cluster))
		require.Equal(t, readers, cluster.Status.ReadReplicas)
	}
	apply(&api.ReadReplicaStatus{DesiredReplicas: 2, ReadyReplicas: new(int32(2)), HealthyReplicas: new(int32(1)), RegisteredReplicas: new(int32(2))})
	apply(&api.ReadReplicaStatus{DesiredReplicas: 2, ReadyReplicas: new(int32), RegisteredReplicas: new(int32)})
	apply(&api.ReadReplicaStatus{DesiredReplicas: 2, HealthyReplicas: new(int32)})
	apply(&api.ReadReplicaStatus{})
	apply(nil)
}
