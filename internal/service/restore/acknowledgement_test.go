package restore

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestAppliedRetainedTargetAbandonDoesNotComplete(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		t.Run(map[bool]string{false: "new acknowledgement", true: "recorded disposition"}[recorded], func(t *testing.T) {
			c, request := freshTargetFixture(t)
			request.Spec.TargetLifecycle = openbaov1alpha1.RestoreTargetLifecycleRetain
			request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Abandon"}
			require.NoError(t, c.Update(t.Context(), request))
			request.Status.Phase = openbaov1alpha1.RestorePhaseUnknown
			appliedAt := metav1.Now()
			request.Status.Target = &openbaov1alpha1.RestoreTargetStatus{UID: "target", AppliedAt: &appliedAt}
			cluster := projectRestoreTarget(request)
			cluster.UID = request.Status.Target.UID
			if recorded {
				request.Status.AdministratorDisposition = openbaov1alpha1.RestoreAdministratorAbandon
				cluster.Spec.Paused = true
				delete(cluster.Annotations, constants.AnnotationRestoreOrigin)
			} else {
				cluster.Annotations[constants.AnnotationRestoreHold] = string(request.UID)
			}
			require.NoError(t, c.Create(t.Context(), cluster))
			require.NoError(t, c.Status().Update(t.Context(), request))

			_, err := NewManager(c, c.Scheme(), nil, nil, "").Reconcile(t.Context(), logr.Discard(), request)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(request), request))
			require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, request.Status.Phase)
			require.Equal(t, openbaov1alpha1.RestoreAdministratorAbandon, request.Status.AdministratorDisposition)
			require.NotNil(t, request.Status.Target.AppliedAt)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.True(t, cluster.Spec.Paused)
			require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
		})
	}
}

func restoreWithAcknowledgement(t *testing.T, action string) *restoreRecoveryFixture {
	t.Helper()
	f := newRestoreRecoveryFixture(t)
	require.NoError(t, f.step(t))
	f.finishAcceptedRestore(t)
	request := f.restore(t)
	require.Equal(t, string(request.UID), request.Status.Execution.OperationID)
	request.Annotations = map[string]string{
		constants.AnnotationRestoreAcknowledge: string(request.UID) + "/" + action,
	}
	require.NoError(t, f.base.Update(t.Context(), request))
	return f
}

func requirePendingRecovery(t *testing.T, request *openbaov1alpha1.OpenBaoRestore, reason string) string {
	t.Helper()
	require.Empty(t, request.Status.AdministratorDisposition)
	condition := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, reason, condition.Reason)
	require.Equal(t, request.Generation, condition.ObservedGeneration)
	require.Equal(t, request.Status.Message, condition.Message)
	return condition.Message
}

func TestRestoreAcknowledgementRetainsUncertainty(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"Abandon", "Resume", "wrong-operation/Abandon", "invalid"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := restoreWithAcknowledgement(t, action)
			err := f.step(t)
			if action == "Resume" {
				require.NoError(t, err, "missing workload Pods must wait without releasing recovery")
			} else {
				require.NoError(t, err)
			}
			cluster, request := f.cluster(t), f.restore(t)
			require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, request.Status.Phase)
			require.Equal(t, 1, f.jobCreates)
			if action == "Abandon" {
				require.True(t, cluster.Spec.Paused)
				require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, cluster.Status.OperationLock)
				require.Equal(t, openbaov1alpha1.RestoreAdministratorDisposition(action), request.Status.AdministratorDisposition)
				require.NotNil(t, request.Status.CompletionTime)
			} else {
				require.Empty(t, request.Status.AdministratorDisposition)
				require.NotEmpty(t, cluster.Annotations[constants.AnnotationRestoreHold])
				f.requireLockHeld(t)
			}
		})
	}
}

func TestAcknowledgementTargetReadError(t *testing.T) {
	for _, action := range []string{"Resume", "Abandon"} {
		t.Run(action, func(t *testing.T) {
			f := restoreWithAcknowledgement(t, action)
			before, target := f.restore(t), f.cluster(t)
			readErr, writeErr := errors.New("private provider response"), errors.New("status unavailable")
			writes := 0
			c := interceptor.NewClient(f.base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok {
						return readErr
					}
					return c.Get(ctx, k, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					require.Equal(t, "status", sub)
					require.IsType(t, &openbaov1alpha1.OpenBaoRestore{}, obj)
					writes++
					if writes == 1 {
						return writeErr
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			attempt := func() error {
				t.Helper()
				_, err := NewManager(c, f.scheme, nil, nil, "").Reconcile(t.Context(), logr.Discard(), f.restore(t))
				require.ErrorIs(t, err, readErr)
				require.Equal(t, target, f.cluster(t))
				return err
			}
			err := attempt()
			require.Equal(t, before, f.restore(t))
			if action == "Abandon" {
				require.Zero(t, writes)
				return
			}
			require.ErrorIs(t, err, writeErr)
			require.NotErrorIs(t, attempt(), writeErr)
			message := requirePendingRecovery(t, f.restore(t), ReasonRecoveryBlocked)
			require.Contains(t, message, "inspect the controller error")
			require.NotContains(t, message, readErr.Error())
			require.NotErrorIs(t, attempt(), writeErr)
			require.Equal(t, 2, writes, "do not write an unchanged diagnostic again")
		})
	}
}

func TestRestoreAcknowledgementRecoversLostWriteResponses(t *testing.T) {
	t.Parallel()
	for _, failCluster := range []bool{false, true} {
		t.Run(map[bool]string{false: "request status", true: "target hold"}[failCluster], func(t *testing.T) {
			t.Parallel()
			f := restoreWithAcknowledgement(t, "Abandon")
			before := f.restore(t)
			lost := errors.New("write applied but response lost")
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*openbaov1alpha1.OpenBaoCluster); ok && failCluster {
						return lost
					}
					return nil
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*openbaov1alpha1.OpenBaoRestore); ok && !failCluster {
						return lost
					}
					return nil
				},
			})
			require.ErrorIs(t, f.step(t), lost)
			if failCluster {
				require.Equal(t, before, f.restore(t), "a failed Abandon must not publish Resume guidance")
			} else {
				require.Equal(t, openbaov1alpha1.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
			}
			f.client = f.base
			require.NoError(t, f.step(t))
			require.Equal(t, openbaov1alpha1.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
			require.True(t, f.cluster(t).Spec.Paused)
			require.Nil(t, f.cluster(t).Status.OperationLock)
			require.Equal(t, 1, f.jobCreates)
		})
	}
}

func TestRestoreCancellationBeforeCommitReleasesHold(t *testing.T) {
	t.Parallel()
	f := newRestoreRecoveryFixture(t)
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	request, cluster := f.restore(t), f.cluster(t)
	require.NoError(t, manager.holdTarget(t.Context(), request, cluster))
	require.NoError(t, f.base.Delete(t.Context(), request))
	require.NoError(t, f.step(t))
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
	require.Zero(t, f.jobCreates)
}

func TestRetainedFailureBeforeExecutionHandsOffPausedTarget(t *testing.T) {
	c, request := freshTargetFixture(t)
	request.Spec.TargetLifecycle = openbaov1alpha1.RestoreTargetLifecycleRetain
	require.NoError(t, c.Update(t.Context(), request))
	request.Status.Phase = openbaov1alpha1.RestorePhaseFailed
	request.Status.Target = &openbaov1alpha1.RestoreTargetStatus{UID: "target", ReservedAt: metav1.Now()}
	require.NoError(t, c.Status().Update(t.Context(), request))
	cluster := projectRestoreTarget(request)
	cluster.UID = "target"
	require.NoError(t, c.Create(t.Context(), cluster))
	_, err := NewManager(c, c.Scheme(), nil, nil, "").Reconcile(t.Context(), logr.Discard(), request)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.True(t, cluster.Spec.Paused)
	require.Empty(t, cluster.Annotations[constants.AnnotationRestoreOrigin])
}

func TestResumeWaitsForOrphanedExecutor(t *testing.T) {
	f := newRestoreRecoveryFixture(t)
	require.NoError(t, f.step(t))
	job := f.job(t)
	require.NoError(t, f.base.Delete(t.Context(), job))
	require.NoError(t, f.step(t))
	r := f.restore(t)
	require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, r.Status.Phase)
	pod := stoppedRestoreExecutor()
	pod.Namespace = r.Namespace
	pod.OwnerReferences[0].Name = job.Name
	pod.OwnerReferences[0].UID = job.UID
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = nil
	require.NoError(t, f.base.Create(t.Context(), pod))
	r.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(r.UID) + "/Resume"}
	require.NoError(t, f.base.Update(t.Context(), r))
	require.NoError(t, f.step(t))
	message := requirePendingRecovery(t, f.restore(t), ReasonRecoveryBlocked)
	require.Contains(t, message, "report termination")
	f.requireLockHeld(t)
}

func TestUnrecoverableResumeExplainsAbandon(t *testing.T) {
	for _, tc := range []struct {
		state, message string
		liveUID        types.UID
	}{
		{"cleanup failed", "Target cleanup failed", ""},
		{"disposable", "Disposable targets cannot resume", ""},
		{"job unbound", "Executor identity is unbound", "original"},
		{"target absent", "Target is absent", ""},
		{"target replaced", "Target UID differs", "replacement"},
		{"target unbound", "Target UID differs", "original"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			c, request := freshTargetFixture(t)
			request.Generation = 7
			request.Spec.TargetLifecycle = openbaov1alpha1.RestoreTargetLifecycleRetain
			if tc.state == "disposable" {
				request.Spec.TargetLifecycle = openbaov1alpha1.RestoreTargetLifecycleDisposable
			}
			request.Annotations = map[string]string{constants.AnnotationRestoreAcknowledge: string(request.UID) + "/Resume"}
			require.NoError(t, c.Update(t.Context(), request))
			request.Status.Phase = openbaov1alpha1.RestorePhaseUnknown
			request.Status.Target = &openbaov1alpha1.RestoreTargetStatus{UID: "original", ReservedAt: metav1.Now()}
			if tc.state == "cleanup failed" {
				request.Status.Target.Cleanup = openbaov1alpha1.RestoreTargetCleanupFailed
			}
			if tc.state == "target unbound" {
				request.Status.Target.UID = ""
			}
			if tc.liveUID != "" {
				cluster := projectRestoreTarget(request)
				cluster.UID = tc.liveUID
				require.NoError(t, c.Create(t.Context(), cluster))
			}
			require.NoError(t, c.Status().Update(t.Context(), request))
			result, err := NewManager(c, c.Scheme(), nil, nil, "").reconcileAcknowledgement(t.Context(), logr.Discard(), request)
			require.NoError(t, err)
			require.Equal(t, restoreRequeueJobCheck, result.RequeueAfter)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(request), request))
			message := requirePendingRecovery(t, request, ReasonRecoveryBlocked)
			require.Contains(t, message, tc.message)
			require.Contains(t, message, "use Abandon")
		})
	}
}

func TestAbandonLosesLockAfterTargetPatch(t *testing.T) {
	t.Parallel()
	f := restoreWithAcknowledgement(t, "Abandon")
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*openbaov1alpha1.OpenBaoCluster); !ok {
				return nil
			}
			live := f.cluster(t)
			require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
			live.Status.OperationLock.RequestUID = "other-request"
			return c.Status().Update(ctx, live)
		},
	})
	require.NoError(t, f.step(t))
	require.True(t, f.cluster(t).Spec.Paused)
	require.EqualValues(t, "other-request", f.cluster(t).Status.OperationLock.RequestUID)
	message := requirePendingRecovery(t, f.restore(t), ReasonRecoveryBlocked)
	require.Contains(t, message, "Target lock changed")
	f.client = f.base
	require.NoError(t, f.step(t))
	message = requirePendingRecovery(t, f.restore(t), ReasonRecoveryBlocked)
	require.Contains(t, message, "another operation")
	require.EqualValues(t, "other-request", f.cluster(t).Status.OperationLock.RequestUID)
}

func TestAbandonWithNameOnlyRestoreLock(t *testing.T) {
	f := restoreWithAcknowledgement(t, "Abandon")
	request := f.restore(t)
	cluster := f.cluster(t)
	// Release 0.7.1 records the request name without a UID.
	lock := cluster.Status.OperationLock
	lock.RequestUID = ""
	lock.Message = "restore " + request.Namespace + "/" + request.Name
	require.NoError(t, f.base.Status().Update(t.Context(), cluster))
	hold := cluster.Annotations[constants.AnnotationRestoreHold]
	require.NotEmpty(t, hold)
	require.NoError(t, f.step(t))
	message := requirePendingRecovery(t, f.restore(t), ReasonRecoveryBlocked)
	require.Contains(t, message, "previous operator")
	unchanged := f.cluster(t)
	require.Equal(t, hold, unchanged.Annotations[constants.AnnotationRestoreHold])
	require.Equal(t, lock, unchanged.Status.OperationLock)
	require.False(t, unchanged.Spec.Paused)

	// A compatible controller completes lock cleanup. Reconcile again
	// with the same acknowledgement and the original target.
	unchanged.Status.OperationLock = nil
	require.NoError(t, f.base.Status().Update(t.Context(), unchanged))
	require.NoError(t, f.step(t))
	require.Equal(t, openbaov1alpha1.RestoreAdministratorAbandon, f.restore(t).Status.AdministratorDisposition)
	require.True(t, f.cluster(t).Spec.Paused)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Equal(t, 1, f.jobCreates)
}
