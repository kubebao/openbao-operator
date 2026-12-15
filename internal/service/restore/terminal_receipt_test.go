package restore

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const (
	uninterruptedRestore = "direct"
	lostReceiptResponse  = "lost receipt response"
	rejectedPhaseWrite   = "rejected phase write"
)

// A fresh manager must reach the same decision from the terminal receipt
// after Kubernetes removes the Job and its Pods.
func TestRestoreFailedJobReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		bound, claimed bool
		want           api.RestorePhase
	}{
		{"bound without claim", true, false, api.RestorePhaseFailed},
		{"bound with claim", true, true, api.RestorePhaseUnknown},
		{"legacy without claim", false, false, api.RestorePhaseUnknown},
		{"legacy with claim", false, true, api.RestorePhaseUnknown},
	} {
		for _, interruption := range []string{uninterruptedRestore, lostReceiptResponse, rejectedPhaseWrite} {
			t.Run(tc.name+"/"+interruption, func(t *testing.T) {
				t.Parallel()
				f := newRestoreRecoveryFixture(t)
				if tc.bound {
					request := f.restore(t)
					request.Status.Execution.TargetUID = f.cluster(t).UID
					require.NotEmpty(t, request.Status.Execution.TargetUID)
					require.NoError(t, f.base.Status().Update(t.Context(), request))
				}
				require.NoError(t, f.step(t))
				f.requireCreatedIdentity(t)
				job := f.job(t)
				if tc.claimed {
					addTerminalClaimant(t, f, job, false)
				}
				before := f.restore(t).Status
				require.Equal(t, tc.bound, before.Execution.TargetUID != "")
				require.Equal(t, tc.claimed, before.SubmissionClaim != nil)
				job.Status.Failed = 1
				job.Status.Conditions = []batchv1.JobCondition{{
					Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "executor exited",
				}}
				require.NoError(t, f.base.Status().Update(t.Context(), job))
				got := observeTerminalResult(t, f, job, interruption, api.RestoreExecutionResultFailed)
				require.Equal(t, tc.want, got.Phase)
				require.Equal(t, api.RestoreExecutionResultFailed, got.Execution.TerminalResult)
				require.NotNil(t, got.Execution.TerminalObservedAt)
				require.Equal(t, before.Execution.OperationID, got.Execution.OperationID)
				require.Equal(t, before.Execution.TargetUID, got.Execution.TargetUID)
				require.Equal(t, job.UID, got.Execution.JobUID)
				require.Equal(t, before.SubmissionClaim, got.SubmissionClaim)
				if interruption == uninterruptedRestore {
					require.Contains(t, got.Message, "executor exited")
					require.Contains(t, got.Message, "kubectl logs job/"+job.Name+" -n "+job.Namespace)
				} else {
					require.NotContains(t, got.Message, "kubectl logs")
					require.NotContains(t, got.Message, "executor exited")
				}
				cluster := f.cluster(t)
				condition := meta.FindStatusCondition(got.Conditions, string(RestoreConditionType))
				require.NotNil(t, condition)
				if tc.want == api.RestorePhaseFailed {
					require.Equal(t, metav1.ConditionFalse, condition.Status)
					require.NotNil(t, got.CompletionTime)
					require.Equal(t, api.RestoreExecutionStageTerminalObserved, got.Execution.Stage)
					require.Contains(t, got.Message, "no snapshot was submitted")
					require.Nil(t, cluster.Status.OperationLock)
					require.Empty(t, cluster.Annotations[constants.AnnotationRestoreHold])
				} else {
					require.Equal(t, metav1.ConditionUnknown, condition.Status)
					require.True(t, meta.IsStatusConditionFalse(got.Conditions, constants.RestoreRecoveryReleasedConditionType))
					require.Nil(t, got.CompletionTime)
					require.Equal(t, api.RestoreExecutionStageUnknown, got.Execution.Stage)
					require.Contains(t, got.Message, "Snapshot application is uncertain")
					require.NotContains(t, got.Message, "after its submission claim")
					f.requireLockHeld(t)
					require.Equal(t, got.Execution.OperationID, cluster.Annotations[constants.AnnotationRestoreHold])
				}
				require.Nil(t, cluster.Status.Restore)
				require.Equal(t, 1, f.jobCreates)
			})
		}
	}
}

// A Job result alone never establishes application on a new target.
func TestRestoreNewTargetJobReceipt(t *testing.T) {
	t.Parallel()
	for _, lifecycle := range []api.RestoreTargetLifecycle{api.RestoreTargetLifecycleRetain, api.RestoreTargetLifecycleDisposable} {
		for _, result := range []api.RestoreExecutionResult{api.RestoreExecutionResultSucceeded, api.RestoreExecutionResultFailed} {
			for _, interruption := range []string{uninterruptedRestore, lostReceiptResponse} {
				t.Run(string(lifecycle)+"/"+string(result)+"/"+interruption, func(t *testing.T) {
					t.Parallel()
					request := preparedRestoreRequest()
					request.Spec.Force = true
					request.Spec.ClusterTemplate = &api.RestoreClusterTemplate{Version: "2.7.0"}
					request.Spec.Source.ExpectedVersion = "2.7.0"
					request.Spec.Source.ExpectedClusterID = "source"
					request.Spec.TargetLifecycle = lifecycle
					f := newPreparedRestoreFixture(t, request)
					require.NoError(t, f.step(t))
					f.requireCreatedIdentity(t)
					job := f.job(t)
					succeeded := result == api.RestoreExecutionResultSucceeded
					addTerminalClaimant(t, f, job, succeeded)
					f.markJobTerminal(t, succeeded)
					got := observeTerminalResult(t, f, job, interruption, result)
					require.Equal(t, api.RestorePhaseUnknown, got.Phase)
					require.Equal(t, result, got.Execution.TerminalResult)
					require.Nil(t, got.Target.AppliedAt)
					if lifecycle == api.RestoreTargetLifecycleRetain {
						require.True(t, meta.IsStatusConditionFalse(got.Conditions, constants.RestoreRecoveryReleasedConditionType))
						require.Contains(t, got.Message, "administrator recovery")
						require.NotContains(t, got.Message, "cleanup")
					} else {
						require.Nil(t, meta.FindStatusCondition(got.Conditions, constants.RestoreRecoveryReleasedConditionType))
						require.Contains(t, got.Message, "cleanup")
						require.NotContains(t, got.Message, "acknowledge")
						require.NotContains(t, got.Message, "Resume")
					}
					if succeeded {
						require.Contains(t, got.Message, "accepted")
					} else {
						require.Contains(t, got.Message, "Snapshot application is uncertain")
					}
					require.Equal(t, 1, f.jobCreates)
					f.requireLockHeld(t)
				})
			}
		}
	}

}

func addTerminalClaimant(t *testing.T, f *restoreRecoveryFixture, job *batchv1.Job, succeeded bool) {
	t.Helper()
	pod := stoppedRestoreExecutor()
	pod.Namespace = job.Namespace
	pod.Labels = map[string]string{batchv1.ControllerUidLabel: string(job.UID)}
	pod.OwnerReferences[0].Name = job.Name
	pod.OwnerReferences[0].UID = job.UID
	if !succeeded {
		pod.Status.Phase = corev1.PodFailed
		pod.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
	}
	require.NoError(t, f.base.Create(t.Context(), pod))
	request := f.restore(t)
	request.Status.SubmissionClaim = &api.RestoreSubmissionClaim{PodUID: pod.UID, ClaimedAt: metav1.Now()}
	require.NoError(t, f.base.Status().Update(t.Context(), request))
}

func observeTerminalResult(t *testing.T, f *restoreRecoveryFixture, job *batchv1.Job, interruption string, result api.RestoreExecutionResult) api.OpenBaoRestoreStatus {
	t.Helper()
	if interruption != uninterruptedRestore {
		interruptTerminalRestore(t, f, interruption, result)
		require.NoError(t, f.base.Delete(t.Context(), job))
		require.NoError(t, f.base.DeleteAllOf(t.Context(), &corev1.Pod{}, client.InNamespace(job.Namespace)))
	}
	require.NoError(t, f.step(t))
	return f.restore(t).Status
}

func interruptTerminalRestore(t *testing.T, f *restoreRecoveryFixture, interruption string, result api.RestoreExecutionResult) {
	t.Helper()
	injected := errors.New(interruption)
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if request, ok := obj.(*api.OpenBaoRestore); ok {
				if interruption == rejectedPhaseWrite && request.Status.Phase != api.RestorePhaseRunning {
					return injected
				}
				if interruption == lostReceiptResponse &&
					request.Status.Execution.Stage == api.RestoreExecutionStageTerminalObserved {
					require.NoError(t, c.Status().Patch(ctx, obj, patch, opts...))
					return injected
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	require.ErrorIs(t, f.step(t), injected)
	f.client = f.base
	saved := f.restore(t).Status
	require.Equal(t, api.RestorePhaseRunning, saved.Phase)
	require.Equal(t, api.RestoreExecutionStageTerminalObserved, saved.Execution.Stage)
	require.Equal(t, result, saved.Execution.TerminalResult)
	f.requireLockHeld(t)
	require.Equal(t, saved.Execution.OperationID, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
}
