package backup

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

func TestInvalidBackupScheduleStillObservesBoundRestoreTest(t *testing.T) {
	cluster := newTestClusterWithBackup("invalid-schedule-active-test", "default")
	cluster.Spec.Backup.Schedule = "0 0 31 2 *"
	run := &api.RestoreTestRun{Name: "missing-bound-child", Namespace: "recovery", UID: "bound-child-uid"}
	c := newTestClient(t, cluster)
	manager := newBackupManager(c)
	require.NoError(t, manager.adminOpsMutator(t.Context(), cluster, func(current *api.OpenBaoCluster) error {
		current.Status.Backup.RestoreTest = &api.RestoreTestStatus{Active: run}
		return nil
	}, adminops.ForceOwnership))
	_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
	require.ErrorContains(t, err, "no future occurrence")
	var stored api.OpenBaoCluster
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
	require.Nil(t, stored.Status.Backup.RestoreTest.Active)
	require.NotNil(t, stored.Status.Backup.RestoreTest.Last)
	require.Equal(t, api.RestoreTestFailed, stored.Status.Backup.RestoreTest.Last.Outcome)
}

func TestInvalidBackupReceiptStillObservesBoundRestoreTest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		active   bool
		childErr error
	}{
		{name: boundChildAbsent, active: true},
		{name: "child read error", active: true, childErr: errors.New("child read unavailable")},
		{name: "inactive but due"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkRestoreTestOnInvalidReceipt(t, tc.active, tc.childErr) })
		})
	}
}

func checkRestoreTestOnInvalidReceipt(t *testing.T, active bool, childErr error) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	cluster := newRestoreTestSource("receipt-error")
	cluster.Status.Initialized = true
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	backup := cluster.Status.Backup
	// The synctest clock starts at midnight. The next backup is due at 03:00 UTC.
	backup.NextScheduledBackup = ptrToTime(now.Add(3 * time.Hour))
	backup.ConsecutiveFailures = 2
	backup.LastFailureTime = ptrToTime(now.Add(-24 * time.Hour))
	backup.LastFailureReason = "EarlierFailure"
	backup.LastFailureMessage = "earlier backup failed"
	previous := backup.NextScheduledBackup.Add(-24 * time.Hour)
	job := newBackupJobForCluster(cluster, "backup-receipt-error-19991231-030000", previous)
	job.Status.Failed = 1
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
	job.Annotations["kubebao.org/backup-attempt"] = ""

	base := newTestClient(t, cluster, job)
	run := &api.RestoreTestRun{
		Name: "bound", Namespace: "destination", UID: "child-uid", Key: "earlier.snap",
		StartedAt: metav1.NewTime(now.Add(-time.Hour)),
	}
	lastSuccess := ptrToTime(now.Add(-48 * time.Hour))
	var wantGets []client.ObjectKey
	if active {
		wantGets = []client.ObjectKey{{Namespace: run.Namespace, Name: run.Name}}
		require.NoError(t, newBackupManager(base).adminOpsMutator(ctx, cluster, func(current *api.OpenBaoCluster) error {
			current.Status.Backup.RestoreTest = &api.RestoreTestStatus{Active: run, LastSuccessTime: lastSuccess}
			return nil
		}, adminops.ForceOwnership))
	}
	var gets, creates []client.ObjectKey
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*api.OpenBaoRestore); ok {
				gets = append(gets, key)
				if childErr != nil {
					return childErr
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*api.OpenBaoRestore); ok {
				creates = append(creates, client.ObjectKeyFromObject(obj))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	key := client.ObjectKeyFromObject(cluster)
	var stored api.OpenBaoCluster
	require.NoError(t, base.Get(ctx, key, &stored))
	want := stored.Status.Backup.DeepCopy()
	for pass := range 2 {
		gets = nil
		_, err := newBackupManager(c).Reconcile(ctx, logr.Discard(), stored.DeepCopy())
		require.ErrorContains(t, err, "decode backup attempt receipt for Job test/"+job.Name)
		if childErr != nil {
			assert.ErrorIs(t, err, childErr)
		}
		assert.Equal(t, wantGets, gets, "child reads on pass %d", pass+1)
		require.Empty(t, creates, "a receipt error must not start another restore test")
		require.NoError(t, base.Get(ctx, key, &stored))
		require.Nil(t, stored.Status.OperationLock)
		if active && childErr == nil && pass == 0 {
			got := stored.Status.Backup.RestoreTest
			require.NotNil(t, got)
			assert.Nil(t, got.Active)
			require.True(t, lastSuccess.Equal(got.LastSuccessTime))
			if assert.NotNil(t, got.Last) {
				require.Equal(t, run.Name, got.Last.Name)
				require.Equal(t, run.Namespace, got.Last.Namespace)
				require.Equal(t, run.Key, got.Last.Key)
				require.Equal(t, "Failed", string(got.Last.Outcome))
				require.Equal(t, "RequestMissing", got.Last.Reason)
				require.True(t, got.Last.FinishedAt.Time.Equal(now))
			}
			want.RestoreTest = got.DeepCopy()
			wantGets = nil
		}
		require.Equal(t, want, stored.Status.Backup, "backup progress on pass %d", pass+1)
		<-time.After(time.Second) // A repeated finish would change the persisted timestamp.
	}
}

func TestManualBackupTriggerByteBudget(t *testing.T) {
	const previousAck = "acknowledged-earlier"
	cases := []struct {
		name    string
		token   string
		allowed bool
	}{
		{name: "maximum ASCII", token: strings.Repeat("x", 1024), allowed: true},
		{name: "maximum JSON escaping", token: strings.Repeat(`"`, 1024), allowed: true},
		{name: "Unicode within byte budget", token: strings.Repeat("界", 341), allowed: true},
		{name: "over ASCII budget", token: strings.Repeat("x", 1025)},
		{name: "over Unicode byte budget", token: strings.Repeat("界", 342)},
		{name: "fits Cluster annotation but not receipt", token: strings.Repeat("x", 262100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("trigger-budget", "default")
			cluster.Spec.Backup.Schedule = "0 * * * *"
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Status.Backup.LastHandledManualTrigger = previousAck
			due := metav1.NewTime(time.Now().UTC().Truncate(time.Hour).Add(-time.Hour))
			cluster.Status.Backup.NextScheduledBackup = &due
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: tc.token}
			c := newTestClient(t, cluster)
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			if tc.allowed {
				require.Equal(t, tc.token, stored.Status.Backup.LastHandledManualTrigger)
				require.Equal(t, 1, len(jobs.Items))
				return
			}
			require.Equal(t, previousAck, stored.Status.Backup.LastHandledManualTrigger)
			require.Len(t, jobs.Items, 1)
			_, err = newBackupManager(c).Reconcile(t.Context(), logr.Discard(), &stored)
			require.NoError(t, err)
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Equal(t, 1, len(jobs.Items), "a rejected request must not block the due scheduled backup")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, previousAck, stored.Status.Backup.LastHandledManualTrigger)
		})
	}
}

func TestBackupLostCreateReply(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		committed, forbidden, replaced, collided bool
	}{
		{name: "committed", committed: true},
		{name: "owned collision with invalid receipt", collided: true},
		{name: "not-committed"},
		{name: "forbidden", forbidden: true},
		{name: "committed after replacement", committed: true, replaced: true},
		{name: "not committed after replacement", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkLostCreateReply(t, tc.committed, tc.forbidden, tc.replaced, tc.collided)
			})
		})
	}
}

func checkLostCreateReply(t *testing.T, committed, forbidden, replaced, collided bool) {
	t.Helper()
	cluster := newTestClusterWithBackup("uncertain-create", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending-request"}
	base := newTestClient(t, cluster)
	creates := 0
	expectedPending := "pending-request"
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); !ok {
				return c.Create(ctx, obj, opts...)
			}
			creates++
			if creates > 1 {
				return c.Create(ctx, obj, opts...)
			}
			if collided {
				other := obj.(*batchv1.Job).DeepCopy()
				other.UID = "concurrent-job"
				other.Annotations["kubebao.org/backup-attempt"] = ""
				other.Status.Failed = 1
				require.NoError(t, c.Create(ctx, other))
				return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, other.Name)
			}
			if replaced {
				// Interleave after the intent write, before the API receives Create.
				var live api.OpenBaoCluster
				require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(cluster), &live))
				require.Equal(t, &api.BackupOperationState{JobName: obj.GetName(), Submitting: true}, live.Status.ControllerState.Backup)
				var receipt map[string]any
				require.NoError(t, json.Unmarshal([]byte(obj.GetAnnotations()["kubebao.org/backup-attempt"]), &receipt))
				require.Equal(t, "pending-request", receipt["manualTrigger"])
				expectedPending = "replacement-request"
				live.Annotations[constants.AnnotationTriggerBackup] = expectedPending
				require.NoError(t, base.Update(ctx, &live))
			}
			if forbidden {
				return apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName(), nil)
			}
			if committed {
				obj.SetUID(types.UID("committed-job-uid"))
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
			}
			return apierrors.NewTimeoutError("create response lost", 1)
		},
	})
	var stored api.OpenBaoCluster
	reconcile := func() (time.Duration, error) {
		t.Helper()
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
		result, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), &stored)
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
		return result.RequeueAfter, err
	}
	requirePending := func() {
		t.Helper()
		require.Equal(t, expectedPending, stored.Annotations[constants.AnnotationTriggerBackup])
		require.Empty(t, stored.Status.Backup.LastHandledManualTrigger)
	}

	_, err := reconcile()
	require.Error(t, err)
	requirePending()
	if forbidden {
		require.Nil(t, stored.Status.OperationLock)
		return
	}
	require.NotNil(t, stored.Status.OperationLock)
	wait, err := reconcile()
	switch {
	case collided:
		require.ErrorContains(t, err, "backup attempt receipt")
		requirePending()
		require.NotNil(t, stored.Status.OperationLock)
		require.NotNil(t, stored.Status.ControllerState.Backup)
		require.False(t, stored.Status.ControllerState.Backup.Submitting)
		require.Zero(t, stored.Status.Backup.ConsecutiveFailures)
		require.Equal(t, 1, creates)
		return
	case committed:
		require.NoError(t, err)
		require.Equal(t, "pending-request", stored.Status.Backup.LastHandledManualTrigger)
		if replaced {
			require.Equal(t, "replacement-request", stored.Annotations[constants.AnnotationTriggerBackup])
		} else {
			require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])
		}
		var jobs batchv1.JobList
		require.NoError(t, base.List(t.Context(), &jobs))
		require.Len(t, jobs.Items, 1)
		require.Equal(t, types.UID("committed-job-uid"), jobs.Items[0].UID)
		require.Equal(t, 1, creates)
		return
	}

	// The Job never appeared. Hold other operations while it still can, then
	// take the pending request again.
	require.NoError(t, err)
	requirePending()
	require.True(t, stored.Status.ControllerState.Backup.Submitting)
	require.Equal(t, 1, creates)
	require.InDelta(t, backupSubmissionGrace, wait, float64(time.Second))
	time.Sleep(wait)
	_, err = reconcile()
	require.NoError(t, err)
	requirePending()
	require.Nil(t, stored.Status.OperationLock)
	require.Equal(t, 1, creates)
	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, 2, creates)
	require.Equal(t, expectedPending, stored.Status.Backup.LastHandledManualTrigger)
	require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])
	require.False(t, stored.Status.ControllerState.Backup.Submitting)
}

func TestExpiredSubmissionCannotReleaseScheduledRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		logger := logr.Discard()
		time.Sleep(3 * time.Hour)
		cluster := newTerminalSiblingCluster()
		due := time.Now().UTC()
		cluster.Status.Backup.NextScheduledBackup = ptrToTime(due)
		c := newTestClient(t, cluster)
		m := newBackupManager(c)
		name := backupJobName(cluster, due)
		submit := func() {
			t.Helper()
			require.NoError(t, m.reserveBackupJob(ctx, cluster, name))
			require.NoError(t, m.markBackupSubmission(ctx, cluster, name, cluster.Name, ""))
		}

		// Two replicas observe the same expired submission without a Job.
		submit()
		time.Sleep(backupSubmissionGrace)
		stale := cluster.DeepCopy()
		observation, err := m.observeBackup(ctx, logger, stale, time.Now().UTC())
		require.NoError(t, err)
		decision := decideBackup(observation)
		require.Equal(t, backupDecisionFinalize, decision.kind)
		reconcileTerminalBackup(t, c, cluster)
		require.Nil(t, cluster.Status.OperationLock)

		// The retry uses the same scheduled name. Pause after Create, before
		// the controller can record that it observed the new Job.
		submit()
		job := newBackupJobForCluster(cluster, name, time.Now().UTC())
		require.NoError(t, c.Create(ctx, job))
		before := cluster.Status.OperationLock.DeepCopy()
		_, err = m.applyBackupDecision(ctx, logger, stale, NewMetrics(cluster.Namespace, cluster.Name), decision)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		require.Equal(t, before, cluster.Status.OperationLock)
		require.Equal(t, &api.BackupOperationState{JobName: name, Submitting: true}, cluster.Status.ControllerState.Backup)
	})
}

// A stopped operator can wake up and create its Job after another replica
// has retried the request. Both Jobs finish and the request counts once.
func TestBackupJobAppearsAfterRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cluster := newTestClusterWithBackup("late-job", "default")
		cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
		cluster.Status.Initialized = true
		cluster.Status.CurrentVersion = cluster.Spec.Version
		cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request"}
		base := newTestClient(t, cluster)
		var late *batchv1.Job
		c := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if job, ok := obj.(*batchv1.Job); ok && late == nil {
					late = job.DeepCopy()
					return errors.New("operator stopped")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		key := client.ObjectKeyFromObject(cluster)
		reconcile := func() error {
			t.Helper()
			require.NoError(t, base.Get(t.Context(), key, cluster))
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, base.Get(t.Context(), key, cluster))
			return err
		}
		require.Error(t, reconcile())
		time.Sleep(backupSubmissionGrace)
		require.NoError(t, reconcile())
		require.NoError(t, reconcile())
		require.Equal(t, "request", cluster.Status.Backup.LastHandledManualTrigger)

		require.NoError(t, base.Create(t.Context(), late))
		var jobs batchv1.JobList
		require.NoError(t, base.List(t.Context(), &jobs))
		require.Len(t, jobs.Items, 2)
		for i := range jobs.Items {
			require.NoError(t, reconcile())
			require.NotNil(t, cluster.Status.OperationLock)
			job := &jobs.Items[i]
			job.Status.Failed = 1
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
			require.NoError(t, base.Status().Update(t.Context(), job))
			require.NoError(t, reconcile())
		}
		for range 3 {
			require.NoError(t, reconcile())
		}
		require.Nil(t, cluster.Status.OperationLock)
		require.NotContains(t, cluster.Annotations, constants.AnnotationTriggerBackup)
		require.Equal(t, "request", cluster.Status.Backup.LastHandledManualTrigger)
		require.NoError(t, base.List(t.Context(), &jobs))
		require.Len(t, jobs.Items, 2)
	})
}

func TestActiveBackupRecoveryUsesLockedJobRegardlessOfListOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal-order", true: "reverse-order"}[reverse], func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			cluster := newTestClusterWithBackup("active-order", "default")
			ownedAttempt := testBackupAttempt(now.Add(-2 * time.Minute))
			ownedAttempt.ManualTrigger = "owned-request"
			owned := newBackupJobForCluster(cluster, backupJobName(cluster, ownedAttempt.ScheduledTime), ownedAttempt.Time)
			owned.Annotations["openbao.org/backup-key"] = "owned-snapshot"
			stampTestBackupReceipt(t, owned, ownedAttempt)
			otherAttempt := testBackupAttempt(now.Add(-time.Minute))
			otherAttempt.ManualTrigger = "other-request"
			other := newBackupJobForCluster(cluster, backupJobName(cluster, otherAttempt.ScheduledTime), otherAttempt.Time)
			stampTestBackupReceipt(t, other, otherAttempt)
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "owned-request"}
			cluster.Status.OperationLock = &api.OperationLockStatus{
				Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
				Message: backupJobLockMessage(owned.Name),
			}
			c := newTestClient(t, cluster, owned, other)
			reader := interceptor.NewClient(c, interceptor.Funcs{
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
			manager := newBackupManager(c).WithReader(reader)
			_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "owned-request", stored.Status.Backup.LastHandledManualTrigger)
			require.Empty(t, stored.Annotations[constants.AnnotationTriggerBackup])

			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(owned), owned))
			owned.Status.Succeeded = 1
			require.NoError(t, c.Status().Update(t.Context(), owned))
			_, err = manager.Reconcile(t.Context(), logr.Discard(), &stored)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Nil(t, stored.Status.OperationLock, "another active Job must not prevent the named Job from finishing")
			stored.Annotations = map[string]string{constants.AnnotationTriggerBackup: "other-request"}
			require.NoError(t, c.Update(t.Context(), &stored))
			_, err = newBackupManager(c).WithReader(reader).Reconcile(t.Context(), logr.Discard(), &stored)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, "other-request", stored.Status.Backup.LastHandledManualTrigger)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Equal(t, 2, len(jobs.Items))
		})
	}
}

func TestPendingSuccessfulBackupPrecedesNewManualRequest(t *testing.T) {
	for _, newerFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "only-success", true: "newer-failure"}[newerFailure], func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Status.Backup.LastBackupName = ""
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "next-request"}
			cluster.Status.OperationLock.Message = backupJobLockMessage(backupJobName(cluster, time.Now().UTC()))
			source.CreationTimestamp = *ptrToTime(time.Now().UTC().Add(-time.Minute))
			var c client.Client
			if newerFailure {
				failed := newBackupJobForCluster(cluster, "newer-failed-job", source.CreationTimestamp.Add(30*time.Second))
				failed.Status.Failed = 1
				c = newTestClient(t, cluster, source, failed)
			} else {
				c = newTestClient(t, cluster, source)
			}
			for i := 0; i < 2; i++ {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
				require.NoError(t, err)
			}
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Equal(t, source.Annotations["openbao.org/backup-key"], stored.Status.Backup.LastBackupName)
			require.Equal(t, "next-request", stored.Annotations[constants.AnnotationTriggerBackup])
			require.NotNil(t, stored.Status.Backup.Retention)
			require.NotNil(t, stored.Status.Backup.Retention.Active)
			require.Equal(t, source.UID, stored.Status.Backup.Retention.Active.SourceJobUID)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.MatchingLabels{
				constants.LabelOpenBaoBackupType: constants.BackupTypeScheduled,
			}))
			expectedJobs := 1
			if newerFailure {
				expectedJobs++
			}
			require.Equal(t, expectedJobs, len(jobs.Items), "record the successful snapshot and reserve retention before another backup")
		})
	}
}

func TestOlderRecoveredReceiptPreservesNewerAttempt(t *testing.T) {
	for _, pending := range []string{"newer-request", "older-request"} {
		t.Run(pending, func(t *testing.T) {
			cluster := newTestClusterWithBackup("older-receipt", "default")
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: pending}
			older := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			newer := older.Add(30 * time.Minute)
			newerNext := newer.Add(time.Hour)
			job := newBackupJobForCluster(cluster, backupJobName(cluster, older), older)
			attempt := testBackupAttempt(older)
			attempt.NextScheduled = older.Add(time.Hour)
			attempt.ManualTrigger = "older-request"
			stampTestBackupReceipt(t, job, attempt)
			reserveTestBackup(cluster, job.Name)
			cluster.Status.Backup.LastAttemptTime = &metav1.Time{Time: newer}
			cluster.Status.Backup.LastAttemptScheduledTime = &metav1.Time{Time: newer}
			cluster.Status.Backup.NextScheduledBackup = &metav1.Time{Time: newerNext}
			cluster.Status.Backup.LastHandledManualTrigger = "newer-request"
			c := newTestClient(t, cluster, job)
			recorder := events.NewFakeRecorder(10)
			for pass := range 2 {
				manager := newBackupManager(c)
				manager.recorder = recorder
				_, err := manager.recoverBackupAttempt(t.Context(), logr.Discard(), cluster.DeepCopy(), job)
				require.NoError(t, err)
				if pass == 0 && pending == attempt.ManualTrigger {
					expectEventContains(t, recorder, ReasonBackupManualTriggerAccepted, pending)
				}
				require.Empty(t, recorder.Events, "an older receipt must not announce a new start or repeat acceptance")
			}
			var stored api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.True(t, newer.Equal(stored.Status.Backup.LastAttemptTime.Time))
			require.True(t, newer.Equal(stored.Status.Backup.LastAttemptScheduledTime.Time))
			require.True(t, newerNext.Equal(stored.Status.Backup.NextScheduledBackup.Time))
			require.Equal(t, pending, stored.Status.Backup.LastHandledManualTrigger)
		})
	}
}

func TestRetentionRecoveryDoesNotRepeatManualAcceptance(t *testing.T) {
	cluster, source := newRetentionSource(t)
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Status.OperationLock = nil
	attempt := testBackupAttempt(time.Now().UTC().Truncate(time.Second).Add(-time.Minute))
	attempt.ManualTrigger = "source-request"
	source.Name = backupJobName(cluster, attempt.ScheduledTime)
	source.CreationTimestamp = metav1.NewTime(attempt.Time)
	stampTestBackupReceipt(t, source, attempt)

	// A retained sibling acknowledged its pending request after this backup
	// succeeded. Enabling retention selects the successful Job again.
	status := cluster.Status.Backup
	status.LastBackupTime = ptrToTime(attempt.Time)
	status.LastAttemptTime = ptrToTime(attempt.Time)
	status.LastAttemptScheduledTime = ptrToTime(attempt.ScheduledTime)
	status.LastHandledManualTrigger = "sibling-request"
	require.True(t, backupSuccessNeedsProcessing(cluster, source))

	c := newTestClient(t, cluster, source)
	recorder := events.NewFakeRecorder(10)
	manager := newBackupManager(c)
	manager.recorder = recorder
	_, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, attempt.ManualTrigger, cluster.Status.Backup.LastHandledManualTrigger)
	require.NotNil(t, cluster.Status.Backup.Retention)
	require.NotNil(t, cluster.Status.Backup.Retention.Active)
	require.Equal(t, source.UID, cluster.Status.Backup.Retention.Active.SourceJobUID)
	for len(recorder.Events) > 0 {
		event := <-recorder.Events
		require.NotContains(t, event, ReasonBackupManualTriggerAccepted)
		require.NotContains(t, event, ReasonBackupStarted)
	}
}

func TestThrottledBackupCreateCanRetry(t *testing.T) {
	cluster := newTestClusterWithBackup("throttled-create", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	const request = "throttled-request"
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: request}
	base := newTestClient(t, cluster)
	creates := 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); !ok {
				return c.Create(ctx, obj, opts...)
			}
			creates++
			if creates == 1 {
				return apierrors.NewTooManyRequests("API priority and fairness rejected Create", 1)
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
	require.True(t, apierrors.IsTooManyRequests(err))
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.OperationLock)
	require.Equal(t, request, cluster.Annotations[constants.AnnotationTriggerBackup])
	_, err = newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, 2, creates)
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, request, cluster.Status.Backup.LastHandledManualTrigger)
	require.Empty(t, cluster.Annotations[constants.AnnotationTriggerBackup])
}

func TestOversizedTriggerCleanupFailurePreservesBackupProgress(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(map[bool]string{false: "due-scheduled-backup", true: "owned-completed-job"}[completed], func(t *testing.T) {
			cluster := newTestClusterWithBackup("cleanup-failure", "default")
			cluster.Spec.Backup.Schedule = "0 * * * *"
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			const previous = "cleanup-previous-ack"
			cluster.Status.Backup.LastHandledManualTrigger = previous
			token := strings.Repeat("x", maxManualBackupTriggerBytes+1)
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: token}
			due := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
			cluster.Status.Backup.NextScheduledBackup = &metav1.Time{Time: due}
			var objects []client.Object
			if completed {
				attempt := testBackupAttempt(due)
				job := newBackupJobForCluster(cluster, backupJobName(cluster, due), due)
				job.Status.Succeeded = 1
				job.Annotations["openbao.org/backup-key"] = "cleanup-completed-snapshot"
				stampTestBackupReceipt(t, job, attempt)
				cluster.Status.OperationLock = &api.OperationLockStatus{
					Operation: api.ClusterOperationBackup, Holder: backupOperationLockHolder,
					Message: backupJobLockMessage(job.Name),
				}
				objects = append(objects, job)
			}
			objects = append(objects, cluster)
			base := newTestClient(t, objects...)
			c := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*api.OpenBaoCluster); ok && patch.Type() == types.JSONPatchType {
						return apierrors.NewForbidden(schema.GroupResource{Group: api.GroupVersion.Group, Resource: "openbaoclusters"},
							obj.GetName(), errors.New("trigger cleanup denied"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorContains(t, err, "trigger cleanup denied")
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.Equal(t, token, cluster.Annotations[constants.AnnotationTriggerBackup])
			require.Equal(t, previous, cluster.Status.Backup.LastHandledManualTrigger)
			var jobs batchv1.JobList
			require.NoError(t, base.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 1)
			if completed {
				require.Equal(t, "cleanup-completed-snapshot", cluster.Status.Backup.LastBackupName)
				require.Nil(t, cluster.Status.OperationLock)
			} else {
				var receipt backupAttemptReceipt
				require.NoError(t, json.Unmarshal([]byte(jobs.Items[0].Annotations[backupAttemptAnnotation]), &receipt))
				require.Empty(t, receipt.ManualTrigger)
			}
		})
	}
}
