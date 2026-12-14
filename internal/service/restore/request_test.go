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
