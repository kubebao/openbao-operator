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
	"k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func (f *restoreHandoff) delayAcquisition(t *testing.T) func() error {
	t.Helper()
	// Keep the original optimistic patch after the acquiring manager exits.
	var pending func() error
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		SubResourcePatch: func(cctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if cluster, ok := obj.(*api.OpenBaoCluster); ok && clusterStatusDelta(t, patch, cluster).OperationLock != nil {
				require.Nil(t, pending)
				pending = func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) }
				cancel()
				return io.ErrUnexpectedEOF
			}
			return c.SubResource(sub).Patch(cctx, obj, patch, opts...)
		},
	})
	request := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
		Reconcile(call, logr.Discard(), request)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotNil(t, pending)
	require.NoError(t, f.submitter.Delete(ctx, request))
	return pending
}

func TestRestoreLockArrivesAfterCancellationCheck(t *testing.T) {
	installRestoreExecutionPolicy(t)
	for _, name := range []string{
		"unlocked", "forced takeover", "full annotations", "existing labels", "matching key", "matching key and value",
	} {
		t.Run(name, func(t *testing.T) {
			var f *restoreHandoff
			if name == "forced takeover" {
				ns := newTestNamespace(t)
				waitForOpenBaoRestoreAdmissionPolicies(t, ns)
				target := createRestoreModelCluster(t, ns)
				request := createRestoreModelRequest(t, ns, target.Name, restoreLifecycleScenario{
					Path: restoreLifecycleForceOverride, NameSuffix: "late",
				})
				f = &restoreHandoff{controller: newControllerClient(t), submitter: k8sClient, request: request}
				f.advance(t, 1)
				setRestoreModelCompetingLock(t, target, api.ClusterOperationBackup)
			} else {
				f = newRestoreHandoff(t, 1)
			}
			original := f.target(t)
			switch name {
			case "existing labels", "matching key", "matching key and value":
				const label = "openbao.org/restore-cancellation"
				original.Labels = map[string]string{
					label:                              testTrueString,
					label + "-" + string(original.UID): testTrueString,
				}
				key := label + "-" + string(f.request.UID)
				if name == "matching key" {
					original.Labels[key] = "keep"
				}
				if name == "matching key and value" {
					original.Labels[key] = testTrueString
				}
				require.NoError(t, k8sClient.Update(ctx, original))
			case "full annotations":
				const key = "example.org/note"
				original.Annotations = map[string]string{
					key: strings.Repeat("x", validation.TotalAnnotationSizeLimitB-len(key)),
				}
				original.Labels = map[string]string{"example.org/keep": "yes"}
				require.NoError(t, k8sClient.Update(ctx, original))
			}
			pending := f.delayAcquisition(t)
			f.advance(t, 1)
			key := client.ObjectKeyFromObject(f.request)
			require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &api.OpenBaoRestore{})))
			require.True(t, apierrors.IsConflict(pending()), "a cancelled acquisition can still change the target")
			after := f.target(t)
			require.Equal(t, original.Generation, after.Generation)
			require.Equal(t, original.Annotations, after.Annotations)
			require.Equal(t, original.Labels, after.Labels)
			require.NotEqual(t, original.ResourceVersion, after.ResourceVersion)
			want := original.Status
			want.RestoreCancellationUID = f.request.UID
			require.Equal(t, want, after.Status)
			f.requireNoJob(t)
		})
	}
}

func TestRestoreLockWinsDuringCancellation(t *testing.T) {
	installRestoreExecutionPolicy(t)
	f := newRestoreHandoff(t, 1)
	pending := f.delayAcquisition(t)
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption,
		) error {
			if target, ok := obj.(*api.OpenBaoCluster); ok && target.Status.RestoreCancellationUID == f.request.UID {
				require.NoError(t, pending())
			}
			return c.SubResource(sub).Patch(call, obj, patch, opts...)
		},
	})
	deleting := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
		Reconcile(ctx, logr.Discard(), deleting)
	require.True(t, apierrors.IsConflict(err), "expected a conflict with the lock write, got %v", err)
	f.request = getRestoreModelRequest(t, deleting.Namespace, deleting.Name)
	require.Contains(t, f.request.Finalizers, api.OpenBaoRestoreFinalizer)
	lock := f.target(t).Status.OperationLock
	require.NotNil(t, lock)
	require.Contains(t, lock.Message, string(deleting.UID))
	f.retire(t)
	require.Empty(t, f.target(t).Status.RestoreCancellationUID)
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
