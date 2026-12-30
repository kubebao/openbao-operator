//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Exercise both upgrade checkpoints and the status apply used by other
// operations. Ignore the separate patches used to acquire and renew locks.
func onAdminOpsWrite(t *testing.T, intercept func(write func() error) error) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
			require.Equal(t, "status", sub)
			return intercept(func() error { return c.Status().Apply(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			write := func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) }
			options := (&client.SubResourcePatchOptions{}).ApplyOptions(opts)
			if options.FieldManager != constants.FieldOwnerAdminOpsStatus {
				return write()
			}
			require.Equal(t, "status", sub)
			return intercept(write)
		},
	}
}

// Interleave two writes to the same status field manager. The API server must
// reject the first write so the retry has to decide what is still current.
func conflictOnFirstAdminOpsWrite(t *testing.T, before func()) client.Client {
	t.Helper()
	first := true
	return interceptor.NewClient(newControllerClient(t), onAdminOpsWrite(t, func(write func() error) error {
		if !first {
			return write()
		}
		first = false
		before()
		err := write()
		require.True(t, apierrors.IsConflict(err), "first write returned %v", err)
		return err
	}))
}
