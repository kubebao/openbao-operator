//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestBackupAfterRestoreRelease(t *testing.T) {
	installRestoreExecutionPolicy(t)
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
			controller := newControllerClient(t)
			// Keep the pre-hold view to exercise a stale backup pass after Abandon.
			earlier := cluster.DeepCopy()
			request := newClaimRequest(t, ns, "retained")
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
				require.NoError(t, controller.Update(ctx, cluster))
			}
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
			reconcileBackup := func(observed *api.OpenBaoCluster) []batchv1.Job {
				t.Helper()
				_, err := newIntegrationBackupManager(t).Reconcile(ctx, discardLogger(), observed)
				require.NoError(t, err)
				var jobs batchv1.JobList
				require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(ns)))
				return jobs.Items
			}
			require.Empty(t, reconcileBackup(readCluster()), "an acknowledgement alone cannot release recovery")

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
		})
	}
}
