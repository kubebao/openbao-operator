package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestTerminalSiblingReceiptRecovery(t *testing.T) {
	// synctest starts on January 1 at midnight UTC. The monthly deadline is
	// later than both receipts' deadlines. The five-minute deadline is earlier.
	for _, schedule := range []struct {
		name, value string
		offset      time.Duration
	}{
		{"monthly", "0 0 1 * *", -time.Second},
		{"monthly-due", "0 0 1 * *", 0},
		{"monthly-overdue", "0 0 1 * *", time.Second},
		{"frequent", "*/5 * * * *", -time.Second},
		{"frequent-due", "*/5 * * * *", 0},
		{"frequent-overdue", "*/5 * * * *", time.Second},
	} {
		for _, older := range []bool{false, true} {
			for _, failed := range []bool{false, true} {
				for _, reverse := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/older=%t/failed=%t/reverse=%t", schedule.name, older, failed, reverse), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							testTerminalSiblingReceipt(t, schedule.value, schedule.offset, older, failed, reverse)
						})
					})
				}
			}
		}
	}
}

func newTerminalSiblingCluster() *api.OpenBaoCluster {
	cluster := newTestClusterWithBackup("terminal-sibling", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	return cluster
}

func reconcileTerminalBackup(t *testing.T, c client.Client, cluster *api.OpenBaoCluster) time.Duration {
	t.Helper()
	result, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	return result.RequeueAfter
}

func testTerminalSiblingReceipt(t *testing.T, scheduleValue string, offset time.Duration, older, failed, reverse bool) {
	t.Helper()
	now := time.Now().UTC()
	cluster := newTerminalSiblingCluster()
	const ownedRequest = "terminal-owned-request"
	const siblingRequest = "terminal-sibling-request"
	ownedAttempt := testBackupAttempt(now.Add(-2 * time.Minute))
	ownedAttempt.ManualTrigger = ownedRequest
	siblingTime := now.Add(-time.Minute)
	if older {
		siblingTime = now.Add(-3 * time.Minute)
	}
	siblingAttempt := testBackupAttempt(siblingTime)
	siblingAttempt.ManualTrigger = siblingRequest
	owned := newBackupJobForCluster(cluster, backupJobName(cluster, ownedAttempt.ScheduledTime), ownedAttempt.Time)
	owned.Annotations["openbao.org/backup-key"] = "terminal-owned-snapshot"
	stampTestBackupReceipt(t, owned, ownedAttempt)
	sibling := newBackupJobForCluster(cluster, backupJobName(cluster, siblingAttempt.ScheduledTime), siblingAttempt.Time)
	sibling.Annotations["openbao.org/backup-key"] = "terminal-sibling-snapshot"
	stampTestBackupReceipt(t, sibling, siblingAttempt)
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: siblingRequest}
	cluster.Status.OperationLock = &api.OperationLockStatus{
		Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
		Message: backupJobLockMessage(owned.Name),
	}
	base := newTestClient(t, cluster, owned, sibling)
	var creates []string
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if job, ok := obj.(*batchv1.Job); ok {
				creates = append(creates, job.Name)
				// The fake client leaves this zero, which would make the result stale.
				job.CreationTimestamp = *ptrToTime(time.Now().UTC())
			}
			return c.Create(ctx, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if jobs, ok := list.(*batchv1.JobList); ok && reverse {
				for i, j := 0, len(jobs.Items)-1; i < j; i, j = i+1, j-1 {
					jobs.Items[i], jobs.Items[j] = jobs.Items[j], jobs.Items[i]
				}
			}
			return nil
		},
	})

	// B's pending request must survive recovery of A's active Job.
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, ownedRequest, cluster.Status.Backup.LastHandledManualTrigger)
	require.Equal(t, siblingRequest, cluster.Annotations[constants.AnnotationTriggerBackup])
	if failed {
		sibling.Status.Failed = 1
	} else {
		sibling.Status.Succeeded = 1
	}
	require.NoError(t, c.Status().Update(t.Context(), sibling))
	reconcileTerminalBackup(t, c, cluster) // B finishes first, while A still owns the operation lock.
	owned.Status.Succeeded = 1
	require.NoError(t, c.Status().Update(t.Context(), owned))
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, owned.Annotations["openbao.org/backup-key"], cluster.Status.Backup.LastBackupName)
	require.True(t, ptrToTime(now).Equal(cluster.Status.Backup.LastBackupTime))
	require.Equal(t, siblingRequest, cluster.Annotations[constants.AnnotationTriggerBackup])
	require.Nil(t, cluster.Status.OperationLock)

	// A schedule edit after A's completion must survive B's older receipt too.
	cluster.Spec.Backup.Schedule = scheduleValue
	require.NoError(t, c.Update(t.Context(), cluster))
	schedule, err := ParseSchedule(cluster.Spec.Backup.Schedule)
	require.NoError(t, err)
	deadline := schedule.Next(now)
	cluster.Status.Backup.NextScheduledBackup = ptrToTime(deadline)
	require.NoError(t, c.Status().Update(t.Context(), cluster))
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, siblingRequest, cluster.Status.Backup.LastHandledManualTrigger)
	require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
	require.Nil(t, cluster.Status.OperationLock)
	latest := ownedAttempt
	if !older {
		latest = siblingAttempt
	}
	require.True(t, ptrToTime(latest.Time).Equal(cluster.Status.Backup.LastAttemptTime))
	require.True(t, ptrToTime(latest.ScheduledTime).Equal(cluster.Status.Backup.LastAttemptScheduledTime))
	require.True(t, ptrToTime(deadline).Equal(cluster.Status.Backup.NextScheduledBackup))
	require.Equal(t, owned.Annotations["openbao.org/backup-key"], cluster.Status.Backup.LastBackupName)
	require.EqualValues(t, 1, cluster.Status.Backup.SuccessfulBackups)
	require.Empty(t, creates)

	// Advance only the synctest clock between recovery and the next reconciliation.
	recovered := cluster.Status.Backup.DeepCopy()
	<-time.After(time.Until(deadline) + offset)
	requeue := reconcileTerminalBackup(t, c, cluster)
	if offset < 0 {
		require.Equal(t, -offset, requeue)
		require.Equal(t, recovered, cluster.Status.Backup)
		require.Empty(t, creates)
		requireBackupReceipts(t, c, cluster, ownedAttempt, siblingAttempt)
		return
	}

	// A late reconciliation still names the Job for the persisted occurrence.
	name := backupJobName(cluster, deadline)
	require.Equal(t, []string{name}, creates)
	scheduled := backupAttemptReceipt{
		Time: deadline.Add(offset), ScheduledTime: deadline, NextScheduled: schedule.Next(deadline),
	}
	require.True(t, ptrToTime(scheduled.Time).Equal(cluster.Status.Backup.LastAttemptTime))
	require.True(t, ptrToTime(scheduled.ScheduledTime).Equal(cluster.Status.Backup.LastAttemptScheduledTime))
	require.True(t, ptrToTime(scheduled.NextScheduled).Equal(cluster.Status.Backup.NextScheduledBackup))
	require.Equal(t, siblingRequest, cluster.Status.Backup.LastHandledManualTrigger)

	submitted := cluster.Status.Backup.DeepCopy()
	<-time.After(time.Second)
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, submitted, cluster.Status.Backup)

	// Check again after the operation lock no longer prevents a second launch.
	var job batchv1.Job
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &job))
	job.Status.Succeeded = 1
	require.NoError(t, c.Status().Update(t.Context(), &job))
	reconcileTerminalBackup(t, c, cluster)
	require.Nil(t, cluster.Status.OperationLock)
	require.EqualValues(t, 2, cluster.Status.Backup.SuccessfulBackups)
	reconcileTerminalBackup(t, c, cluster)
	require.Len(t, creates, 1)
	requireBackupReceipts(t, c, cluster, ownedAttempt, siblingAttempt, scheduled)
}

func TestTerminalSiblingMissingManualReceipt(t *testing.T) {
	for _, pending := range []string{"older", "newer"} {
		for _, kind := range []string{"legacy", "scheduled"} {
			t.Run(pending+"/"+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					testMissingManualReceipt(t, pending, kind)
				})
			})
		}
	}
}

func testMissingManualReceipt(t *testing.T, pending, kind string) {
	t.Helper()
	now := time.Now().UTC()
	cluster := newTerminalSiblingCluster()
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: pending}
	cluster.Status.Backup.LastBackupTime = ptrToTime(now)
	cluster.Status.Backup.LastBackupName = "current-snapshot"
	terminalJob := func(request string, age time.Duration) *batchv1.Job {
		t.Helper()
		at := now.Add(-age)
		job := newBackupJobForCluster(cluster, backupJobName(cluster, at), at)
		job.Status.Succeeded = 1
		job.Annotations["openbao.org/backup-key"] = request + "-snapshot"
		attempt := testBackupAttempt(at)
		if request != pending {
			attempt.ManualTrigger = request
			stampTestBackupReceipt(t, job, attempt)
		} else if kind == "scheduled" {
			stampTestBackupReceipt(t, job, attempt)
		}
		return job
	}

	// Neither a legacy Job nor a scheduled receipt acknowledges the pending request.
	c := newTestClient(t, cluster, terminalJob("older", 2*time.Minute), terminalJob("newer", time.Minute))
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, pending, cluster.Status.Backup.LastHandledManualTrigger)
	require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
	recorded := cluster.Status.Backup.DeepCopy()
	<-time.After(time.Second)
	reconcileTerminalBackup(t, c, cluster)
	require.Equal(t, recorded, cluster.Status.Backup)
	var jobs batchv1.JobList
	require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
	require.Len(t, jobs.Items, 3)
	var submitted batchv1.Job
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: backupJobName(cluster, now)}
	require.NoError(t, c.Get(t.Context(), key, &submitted))
	var receipt backupAttemptReceipt
	require.NoError(t, json.Unmarshal([]byte(submitted.Annotations[backupAttemptAnnotation]), &receipt))
	require.Equal(t, pending, receipt.ManualTrigger)
	require.Equal(t, now, receipt.Time)
	require.Equal(t, now, receipt.ScheduledTime)
}

func requireBackupReceipts(t *testing.T, c client.Client, cluster *api.OpenBaoCluster, want ...backupAttemptReceipt) {
	t.Helper()
	var jobs batchv1.JobList
	require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
	got := make([]backupAttemptReceipt, len(jobs.Items))
	for i := range jobs.Items {
		job := &jobs.Items[i]
		require.NoError(t, json.Unmarshal([]byte(job.Annotations[backupAttemptAnnotation]), &got[i]))
		// Kubernetes decodes persisted deadlines in the local time zone.
		got[i].ScheduledTime = got[i].ScheduledTime.UTC()
		got[i].NextScheduled = got[i].NextScheduled.UTC()
		require.Equal(t, backupJobName(cluster, got[i].ScheduledTime), job.Name)
	}
	require.ElementsMatch(t, want, got)
}
