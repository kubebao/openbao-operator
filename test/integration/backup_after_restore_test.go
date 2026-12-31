//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestBackupAfterRestoreRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		scheduled   bool
		replacement bool
		paused      bool
	}{
		{name: "manual after resume"},
		{name: "scheduled after resume", scheduled: true},
		{name: "replacement after abandon", replacement: true},
		{name: "original remains paused after abandon", paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newTestNamespace(t)
			createTarget := func() *api.OpenBaoCluster {
				t.Helper()
				cluster := newMinimalClusterObj(ns, "target")
				cluster.Spec.Replicas = 1
				cluster.Spec.Backup = &api.BackupSchedule{
					Schedule:    "0 * * * *",
					Target:      api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket},
					JWTAuthRole: "backup",
					Image:       "openbao-backup:dev",
				}
				if !tc.scheduled {
					cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "after-recovery"}
				}
				require.NoError(t, k8sClient.Create(ctx, cluster))
				updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
					s.Initialized = true
					s.Phase = api.ClusterPhaseRunning
					s.CurrentVersion = cluster.Spec.Version
					if tc.scheduled || tc.paused {
						due := metav1.NewTime(time.Now().UTC().Truncate(time.Hour).Add(-time.Hour))
						s.Backup = &api.BackupStatus{NextScheduledBackup: &due}
					}
				})
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				return cluster
			}

			cluster := createTarget()
			// Keep the pre-hold view to exercise a stale backup pass after Abandon.
			earlier := cluster.DeepCopy()
			request := newClaimRequest(t, ns, "retained")
			var voter *corev1.Pod
			request.Status.Phase = api.RestorePhaseUnknown
			request.Status.Execution.TargetUID = cluster.UID
			request.Status.Execution.Stage = api.RestoreExecutionStageUnknown
			action := api.RestoreAdministratorResume
			if tc.replacement {
				action = api.RestoreAdministratorAbandon
				require.NoError(t, k8sClient.Delete(ctx, cluster, client.Preconditions{UID: &cluster.UID}))
				cluster = createTarget()
				require.NotEqual(t, request.Status.Execution.TargetUID, cluster.UID)
			} else {
				// Model the completed restart. Restore still owns the release decision.
				now := metav1.Now()
				request.Status.Restart = &api.RestoreRestartStatus{
					Pods:        []api.RestoreRestartPod{{Name: "target-0", UID: "original-pod", StatefulSetUID: "original-sts"}},
					CompletedAt: &now,
				}
				if tc.paused {
					action = api.RestoreAdministratorAbandon
				}
				if cluster.Annotations == nil {
					cluster.Annotations = make(map[string]string)
				}
				cluster.Annotations[constants.AnnotationRestoreHold] = string(request.UID)
				require.NoError(t, k8sClient.Update(ctx, cluster))
				if action == api.RestoreAdministratorResume {
					voter = createResumeReplacement(t, cluster, request)
				}
			}
			controller := newControllerClient(t)
			require.NoError(t, controller.Status().Update(ctx, request))
			request.Annotations = map[string]string{
				constants.AnnotationRestoreAcknowledge: string(request.UID) + "/" + string(action),
			}
			require.NoError(t, k8sClient.Update(ctx, request))

			readCluster := func() *api.OpenBaoCluster {
				t.Helper()
				var current api.OpenBaoCluster
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &current))
				return &current
			}
			var creates backupSubmissionCreates
			backupClient := interceptor.NewClient(controller, interceptor.Funcs{Create: creates.record})
			reconcileBackup := func(observed *api.OpenBaoCluster) []batchv1.Job {
				t.Helper()
				_, err := newIntegrationBackupManagerWithClient(t, backupClient).Reconcile(ctx, discardLogger(), observed)
				require.NoError(t, err)
				var jobs batchv1.JobList
				require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(ns)))
				return jobs.Items
			}
			require.Empty(t, reconcileBackup(readCluster()), "an acknowledgement alone cannot release recovery")

			require.Empty(t, creates.jobs)
			if voter != nil {
				interruptResumeBeforeDisposition(t, controller, request, voter)
				target := readCluster()
				require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, target.Status.OperationLock)
				require.Empty(t, reconcileBackup(target), "the release receipt is not yet durable")
				require.Empty(t, creates.jobs)
			}

			// A new controller can finish after the hold and lock were released.
			manager := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(k8sClient)
			_, err := manager.Reconcile(ctx, discardLogger(), request)
			require.NoError(t, err)
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(request), request))
			require.Equal(t, api.RestorePhaseUnknown, request.Status.Phase)
			require.Equal(t, action, request.Status.AdministratorDisposition)
			require.False(t, request.Status.CompletionTime.IsZero())
			released := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
			require.NotNil(t, released)
			require.Equal(t, metav1.ConditionTrue, released.Status)
			require.Equal(t, request.Generation, released.ObservedGeneration)

			if tc.paused {
				require.True(t, readCluster().Spec.Paused)
				require.Empty(t, reconcileBackup(earlier), "a stale backup caller must respect the paused target")
				require.Empty(t, creates.jobs)
				require.Equal(t, "after-recovery", readCluster().Annotations[constants.AnnotationTriggerBackup])
				return
			}
			jobs := reconcileBackup(readCluster())
			require.Len(t, jobs, 1)
			require.True(t, metav1.IsControlledBy(&jobs[0], cluster))
			current := readCluster()
			require.NotNil(t, current.Status.Backup)
			require.NotNil(t, current.Status.Backup.LastAttemptTime)
			if tc.scheduled {
				require.Empty(t, current.Status.Backup.LastHandledManualTrigger)
			} else {
				require.Equal(t, "after-recovery", current.Status.Backup.LastHandledManualTrigger)
				require.Empty(t, current.Annotations[constants.AnnotationTriggerBackup])
			}
			again := reconcileBackup(current)
			require.Len(t, again, 1)
			require.Equal(t, jobs[0].UID, again[0].UID)
			require.Equal(t, []string{jobs[0].Name}, creates.jobs)
		})
	}
}

func createResumeReplacement(t *testing.T, cluster *api.OpenBaoCluster, request *api.OpenBaoRestore) *corev1.Pod {
	t.Helper()
	createTLSSecret(t, cluster.Namespace, cluster.Name)
	createRestoreVoterPool(t, cluster)
	var sts appsv1.StatefulSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &sts))
	original := &request.Status.Restart.Pods[0]
	original.StatefulSetUID = sts.UID
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace, Name: original.Name, Labels: sts.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec: *sts.Spec.Template.Spec.DeepCopy(),
	}
	require.NoError(t, k8sClient.Create(ctx, pod))
	require.NotEqual(t, original.UID, pod.UID)
	updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
		s.OperationLock = &api.OperationLockStatus{
			Operation: api.ClusterOperationRestore, RequestUID: request.UID,
			Holder: constants.ControllerNameOpenBaoRestore + "/" + request.Name,
		}
	})
	return pod
}

type resumeVoter struct {
	name  string
	reads int
}

func (v *resumeVoter) ReadRaftConfiguration(context.Context) (*portopenbao.RaftConfigurationResponse, error) {
	v.reads++
	return &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{
		Servers: []portopenbao.RaftServer{{NodeID: v.name, Voter: true, Leader: true}},
	}}, nil
}

func (*resumeVoter) StepDownLeader(context.Context) error {
	return errors.New("unexpected step-down after restart completion")
}

func interruptResumeBeforeDisposition(t *testing.T, controller client.WithWatch, request *api.OpenBaoRestore, pod *corev1.Pod) {
	t.Helper()
	key := client.ObjectKeyFromObject(request)
	var target api.OpenBaoCluster
	targetKey := client.ObjectKey{Namespace: request.Namespace, Name: request.Spec.Cluster}
	m := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(k8sClient)
	_, err := m.Reconcile(ctx, discardLogger(), request)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, key, request))
	require.Empty(t, request.Status.AdministratorDisposition)
	condition := meta.FindStatusCondition(request.Status.Conditions, constants.RestoreRecoveryReleasedConditionType)
	require.NotNil(t, condition)
	require.Equal(t, restore.ReasonRecoveryWaitingForPod, condition.Reason)
	require.NoError(t, k8sClient.Get(ctx, targetKey, &target))
	require.Equal(t, string(request.UID), target.Annotations[constants.AnnotationRestoreHold])
	require.NotNil(t, target.Status.OperationLock)
	require.Equal(t, request.UID, target.Status.OperationLock.RequestUID)

	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	require.NoError(t, k8sClient.Status().Update(ctx, pod))
	stop := errors.New("stopped before the disposition write")
	fault := interceptor.NewClient(controller, interceptor.Funcs{
		SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if r, ok := obj.(*api.OpenBaoRestore); ok && sub == "status" && r.Status.AdministratorDisposition == api.RestoreAdministratorResume {
				return stop
			}
			return c.SubResource(sub).Patch(call, obj, patch, opts...)
		},
	})
	voter := &resumeVoter{name: pod.Name}
	healthReads := 0
	m = restore.NewManager(fault, k8sScheme, nil, nil, "").WithReader(k8sClient).
		WithIntegrationHealthReader(func(_ context.Context, config portopenbao.ClientConfig) (*portopenbao.HealthStatus, error) {
			require.Equal(t, "https://target-0.target."+request.Namespace+".svc:8200", config.BaseURL)
			require.Equal(t, []byte("test-ca"), config.CACert)
			healthReads++
			return &portopenbao.HealthStatus{Initialized: true}, nil
		}).
		WithRecoveryClientFactory(func(_ context.Context, cluster *api.OpenBaoCluster, active string) (restore.RecoveryClient, error) {
			require.Equal(t, target.UID, cluster.UID)
			require.Equal(t, pod.Name, active)
			return voter, nil
		})
	_, err = m.Reconcile(ctx, discardLogger(), request)
	require.ErrorIs(t, err, stop)
	require.Positive(t, healthReads)
	require.Positive(t, voter.reads)
	require.NoError(t, k8sClient.Get(ctx, key, request))
	require.Empty(t, request.Status.AdministratorDisposition)
	require.Equal(t, api.RestorePhaseUnknown, request.Status.Phase)
}
