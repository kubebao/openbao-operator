//go:build integration

package integration

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestRestoreLockArrivesAfterCancellationCheck(t *testing.T) {
	installRestoreExecutionPolicy(t)
	t.Run("first empty read", func(t *testing.T) { checkDelayedRestoreLock(t, 1) })
	t.Run("after five empty reads", func(t *testing.T) { checkDelayedRestoreLock(t, 5) })
}

func checkDelayedRestoreLock(t *testing.T, emptyReads int) {
	t.Helper()
	f := newRestoreHandoff(t, 1)
	old := f.request.DeepCopy()
	var pending func() error
	delivered := false
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok && cluster.Status.OperationLock != nil {
				require.Nil(t, pending)
				f.retire(t)
				pending = func() error { return c.SubResource(sub).Patch(call, obj, patch, opts...) }
				return io.ErrUnexpectedEOF
			}
			return c.SubResource(sub).Patch(call, obj, patch, opts...)
		},
		Get: func(call context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if err := c.Get(call, key, obj, opts...); err != nil {
				return err
			}
			// The original patch lands just after an empty lock observation.
			if cluster, ok := obj.(*api.OpenBaoCluster); ok && pending != nil && !delivered {
				require.Nil(t, cluster.Status.OperationLock)
				emptyReads--
				if emptyReads == 0 {
					require.NoError(t, pending())
					delivered = true
				}
			}
			return nil
		},
	})
	_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(racing).
		Reconcile(ctx, logr.Discard(), old)
	require.NoError(t, err)
	require.True(t, delivered)
	require.Nil(t, f.target(t).Status.OperationLock)
	f.requireNoJob(t)
}

func TestRestoreReportsOverrideAfterRequestEdit(t *testing.T) {
	installRestoreExecutionPolicy(t)
	namespace := newTestNamespace(t)
	waitForOpenBaoRestoreAdmissionPolicies(t, namespace)
	cluster := createRestoreModelCluster(t, namespace)
	request := createRestoreModelRequest(t, namespace, cluster.Name, restoreLifecycleScenario{
		Path: restoreLifecycleForceOverride, NameSuffix: "edited",
	})
	f := &restoreHandoff{controller: newControllerClient(t), request: request}
	f.advance(t, 1)
	setRestoreModelCompetingLock(t, cluster, api.ClusterOperationBackup)
	edited := false
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if err := c.SubResource(sub).Patch(call, obj, patch, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*api.OpenBaoCluster); ok && !edited {
				current := getRestoreModelRequest(t, namespace, request.Name)
				current.Labels = map[string]string{"example.org/change": "after-override"}
				require.NoError(t, k8sClient.Update(call, current))
				edited = true
			}
			return nil
		},
	})
	var audit []string
	logger := funcr.New(func(_, message string) {
		if strings.Contains(message, logging.EventOperationLockForceAcquired) {
			audit = append(audit, message)
		}
	}, funcr.Options{})
	recorder := events.NewFakeRecorder(4)
	mgr := restore.NewManager(racing, k8sScheme, recorder, nil, "").WithReader(k8sClient)
	_, err := mgr.Reconcile(ctx, logger, f.request)
	require.NoError(t, err)
	require.True(t, edited)
	assertRestoreModelLock(t, namespace, cluster.Name, api.ClusterOperationRestore, true)
	current := getRestoreModelRequest(t, namespace, request.Name)
	require.Equal(t, api.RestorePhaseValidating, current.Status.Phase)
	require.Nil(t, current.Status.Execution)
	f.requireNoJob(t)
	require.Len(t, audit, 1)
	require.Contains(t, audit[0], constants.ControllerNameOpenBaoCluster+"/backup")
	require.Len(t, recorder.Events, 1)
	require.Contains(t, <-recorder.Events, "Warning "+restore.ReasonOperationLockOverride)
	_, err = mgr.Reconcile(ctx, logger, current)
	require.NoError(t, err)
	require.Len(t, audit, 1)
	require.Len(t, recorder.Events, 1)
	require.Contains(t, <-recorder.Events, restore.ReasonRestoreStarted)
}

func TestRestoreAbandonWithdrawnAfterHoldClears(t *testing.T) {
	installRestoreExecutionPolicy(t)
	f := newRestoreHandoff(t, 3)
	markRestoreModelJobStatus(t, f.request.Namespace, f.request.Name, 1, 0)
	f.advance(t, 1)
	request := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	require.Equal(t, api.RestorePhaseUnknown, request.Status.Phase)
	require.Nil(t, request.Status.Restart)
	request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Abandon"}
	require.NoError(t, k8sClient.Update(ctx, request))
	withdrawn := false
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		Patch: func(call context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption,
		) error {
			if err := c.Patch(call, obj, patch, opts...); err != nil {
				return err
			}
			if target, ok := obj.(*api.OpenBaoCluster); ok && target.Spec.Paused {
				current := getRestoreModelRequest(t, request.Namespace, request.Name)
				delete(current.Annotations, constants.AnnotationRestoreAcknowledge)
				require.NoError(t, k8sClient.Update(call, current))
				withdrawn = true
			}
			return nil
		},
	})
	_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
		Reconcile(ctx, logr.Discard(), request)
	require.True(t, err == nil || apierrors.IsConflict(err), "stale disposition: %v", err)
	require.True(t, withdrawn)
	f.advance(t, 1)
	target := f.target(t)
	require.True(t, target.Spec.Paused)
	require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, target.Status.OperationLock)
	require.Empty(t, f.request.Status.AdministratorDisposition)
	require.Nil(t, f.request.Status.CompletionTime)
}
