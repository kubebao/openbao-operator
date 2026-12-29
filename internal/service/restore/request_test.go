package restore

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func TestRestoreHoldRequiresCurrentRequest(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"prepare", "abandon", "cancel"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := newRestoreRecoveryFixture(t)
			m := NewManager(f.client, f.scheme, nil, nil, "")
			request := f.restore(t)
			marker := ""
			if action != "prepare" {
				require.NoError(t, m.holdTarget(t.Context(), request, f.cluster(t)))
				marker = string(request.UID)
			}
			current := request.DeepCopy()
			current.Annotations = map[string]string{"example.org/change": "new"}
			require.NoError(t, f.base.Update(t.Context(), current))
			var err error
			switch action {
			case "prepare":
				err = m.holdTarget(t.Context(), request, f.cluster(t))
			case "abandon":
				_, err = m.releaseAcknowledgedTarget(t.Context(), request, api.RestoreAdministratorAbandon)
			case "cancel":
				err = m.releaseClusterLock(t.Context(), testLogger(), request)
			}
			require.ErrorIs(t, err, errRestoreObservationChanged)
			cluster := f.cluster(t)
			require.Equal(t, marker, cluster.Annotations[constants.AnnotationRestoreHold])
			require.False(t, cluster.Spec.Paused)
			f.requireLockHeld(t)
		})
	}
}

func TestRestoreCancellationRechecksHoldOnLockConflict(t *testing.T) {
	t.Parallel()
	f := newRestoreRecoveryFixture(t)
	request := f.restore(t)
	require.NoError(t, f.base.Delete(t.Context(), request))
	// A hold prepared before the deletion reaches the API server just before
	// cancellation would release the lock. The release must start over.
	installed := false
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok && cluster.Status.OperationLock == nil && !installed {
				installed = true
				current := f.cluster(t)
				current.Annotations = map[string]string{constants.AnnotationRestoreHold: string(request.UID)}
				require.NoError(t, f.base.Update(ctx, current))
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	require.NoError(t, f.step(t))
	require.True(t, installed)
	f.requireLockHeld(t)
	require.Contains(t, f.restore(t).Finalizers, api.OpenBaoRestoreFinalizer)
	f.client = f.base
	require.NoError(t, f.step(t))
	require.True(t, apierrors.IsNotFound(f.base.Get(t.Context(), f.key, &api.OpenBaoRestore{})))
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
	require.Zero(t, f.jobCreates)
}

func TestRestoreLockSkipsReplacedFreshTarget(t *testing.T) {
	t.Parallel()
	c, request := freshTargetFixture(t)
	request.Status.Target = &api.RestoreTargetStatus{UID: "original"}
	require.NoError(t, c.Status().Update(t.Context(), request))
	replacement := newRestoreObservationCluster(request)
	require.NoError(t, c.Create(t.Context(), replacement))
	manager := NewManager(c, c.Scheme(), nil, nil, "")
	_, err := manager.acquireRestoreLock(t.Context(), request, replacement, nil)
	require.ErrorIs(t, err, errRestoreObservationChanged)

	lock := restoreOperationLock(request)
	replacement.Status.OperationLock = &api.OperationLockStatus{Operation: lock.Operation, Holder: lock.Holder}
	require.NoError(t, c.Status().Update(t.Context(), replacement))
	require.NoError(t, manager.releaseClusterLock(t.Context(), testLogger(), request))
	current := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(replacement), current))
	require.Equal(t, replacement.ResourceVersion, current.ResourceVersion)
	require.Equal(t, replacement.Status.OperationLock, current.Status.OperationLock)
}

func TestRestoreCancellationRetriesInterruptedTargetWrite(t *testing.T) {
	t.Parallel()
	const lostResponse = "lost response"
	for _, response := range []string{"unchanged response", "pruned field", lostResponse} {
		t.Run(response, func(t *testing.T) {
			t.Parallel()
			f := newRestoreRecoveryFixture(t)
			cluster := f.cluster(t)
			cluster.Status.OperationLock = nil
			require.NoError(t, f.base.Status().Update(t.Context(), cluster))
			request := f.restore(t)
			require.NoError(t, f.base.Delete(t.Context(), request))
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					target := obj.(*api.OpenBaoCluster)
					require.Equal(t, request.UID, target.Status.RestoreCancellationUID)
					switch response {
					case lostResponse:
						require.NoError(t, c.SubResource(sub).Patch(ctx, obj, patch, opts...))
						return io.ErrUnexpectedEOF
					case "pruned field":
						target.ResourceVersion += "1"
						target.Status.RestoreCancellationUID = ""
					}
					return nil
				},
			})
			err := f.step(t)
			current := f.cluster(t)
			if response == lostResponse {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Equal(t, request.UID, current.Status.RestoreCancellationUID)
			} else {
				require.ErrorContains(t, err, "status.restoreCancellationUID")
				require.Empty(t, current.Status.RestoreCancellationUID)
			}
			require.Contains(t, f.restore(t).Finalizers, api.OpenBaoRestoreFinalizer)
			f.client = f.base
			require.NoError(t, f.step(t))
			require.True(t, apierrors.IsNotFound(f.base.Get(t.Context(), f.key, &api.OpenBaoRestore{})))
			after := f.cluster(t)
			require.Equal(t, request.UID, after.Status.RestoreCancellationUID)
			if response == lostResponse {
				require.Equal(t, current.ResourceVersion, after.ResourceVersion)
			}
			require.Nil(t, after.Status.OperationLock)
			require.Zero(t, f.jobCreates)
		})
	}
}

func TestRestoreLostAcquisitionResponseKeepsLiveReservation(t *testing.T) {
	t.Parallel()
	f := newRestoreRecoveryFixture(t)
	cluster := f.cluster(t)
	cluster.Status.OperationLock = nil
	require.NoError(t, f.base.Status().Update(t.Context(), cluster))
	writes := 0
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			writes++
			require.NoError(t, c.SubResource(sub).Patch(ctx, obj, patch, opts...))
			return io.ErrUnexpectedEOF
		},
	})
	require.ErrorIs(t, f.step(t), io.ErrUnexpectedEOF)
	require.Equal(t, 1, writes)
	f.requireLockHeld(t)
	require.Zero(t, f.jobCreates)
	f.client = f.base
	require.NoError(t, f.step(t))
	f.requireCreatedIdentity(t)
	require.Equal(t, 1, f.jobCreates)
}

func TestRestoreHoldReleaseRechecksOwnerOnConflict(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"new request", "new hold", "unrelated edit", "interrupted unlock"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f := newRestoreRecoveryFixture(t)
			request := f.restore(t)
			attempts := 0
			c := interceptor.NewClient(f.base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					attempts++
					if attempts == 1 {
						target := f.cluster(t)
						target.Labels = map[string]string{"example.org/change": "conflict"}
						switch change {
						case "interrupted unlock":
							return io.ErrUnexpectedEOF
						case "new request":
							current := f.restore(t)
							current.Finalizers = nil
							require.NoError(t, f.base.Update(ctx, current))
							require.NoError(t, f.base.Delete(ctx, current))
							current.UID, current.ResourceVersion = "successor", ""
							require.NoError(t, f.base.Create(ctx, current))
						case "new hold":
							target.Annotations = map[string]string{constants.AnnotationRestoreHold: "another-operation"}
						}
						require.NoError(t, f.base.Update(ctx, target))
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			err := NewManager(c, f.scheme, nil, nil, "").finishHoldRelease(t.Context(), request, f.cluster(t))
			if change == "unrelated edit" || change == "interrupted unlock" {
				require.NoError(t, err)
				require.Equal(t, 2, attempts)
				require.Nil(t, f.cluster(t).Status.OperationLock)
				return
			}
			require.ErrorIs(t, err, errRestoreObservationChanged)
			require.Equal(t, 1, attempts)
			f.requireLockHeld(t)
		})
	}
}

func TestRestoreLegacyReservationRequiresMatchingUID(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"renew", "release"} {
		for _, owner := range []string{"same", "replaced", "unbound", "conflict"} {
			t.Run(action+"/"+owner, func(t *testing.T) {
				t.Parallel()
				f := newRestoreRecoveryFixture(t)
				target := f.cluster(t)
				request := f.restore(t)
				old := request.DeepCopy()
				old.UID = "old-uid"
				held := target.Status.OperationLock
				held.RequestUID = ""
				held.Message = restoreLockMessage(request)
				if owner == "replaced" {
					held.Message = restoreLockMessage(old)
				}
				if owner == "unbound" {
					held.Message = ""
				}
				require.NoError(t, f.base.Status().Update(t.Context(), target))
				cli := f.client
				probe := &operationLockConflictProbe{}
				if owner == "conflict" {
					other := held.DeepCopy()
					other.Message = restoreLockMessage(old)
					cli = interceptor.NewClient(f.base, operationLockConflictOnce(t, target, other, probe))
				}
				m := NewManager(cli, f.scheme, nil, nil, "")
				var err error
				if action == "renew" {
					_, err = m.acquireRestoreLock(t.Context(), request, target, nil)
				} else {
					err = m.releaseRestoreLock(t.Context(), request, target)
				}
				live := f.cluster(t).Status.OperationLock
				if owner == "same" {
					require.NoError(t, err)
					if action == "release" {
						require.Nil(t, live)
					} else {
						require.NotNil(t, live)
						require.Equal(t, request.UID, live.RequestUID)
					}
					return
				}
				require.ErrorIs(t, err, opslifecycle.ErrLockHeld)
				require.NotNil(t, live)
				require.Empty(t, live.RequestUID)
				if owner != "unbound" {
					require.Equal(t, restoreLockMessage(old), live.Message)
				}
				if owner == "conflict" {
					require.True(t, probe.injected)
					require.Equal(t, 1, probe.patchAttempts)
				}
			})
		}
	}
}

func TestRestoreLockIsBoundToOneRequestUID(t *testing.T) {
	t.Parallel()
	f := newRestoreRecoveryFixture(t)
	target := f.cluster(t)
	request := f.restore(t)
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	target.Status.OperationLock = nil
	require.NoError(t, f.base.Status().Update(t.Context(), target))
	_, err := manager.acquireRestoreLock(t.Context(), request, target, nil)
	require.NoError(t, err)
	live := f.cluster(t)
	next := request.DeepCopy()
	next.UID = "another-uid"
	live.Status.OperationLock.Message = restoreLockMessage(next)
	require.False(t, restoreOperationLock(next).IsHeldBy(live.Status.OperationLock))
	require.True(t, restoreOperationLock(request).IsHeldBy(live.Status.OperationLock))
}
