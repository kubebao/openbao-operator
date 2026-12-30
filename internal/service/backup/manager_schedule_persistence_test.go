package backup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

const testEveryMinuteBackupSchedule = "* * * * *"

func TestApplyBackupDecision_PersistsInitialSchedule(t *testing.T) {
	tests := []struct {
		name    string
		kind    backupDecisionKind
		blocker backupBlockerKind
	}{
		{name: "idle", kind: backupDecisionIdle},
		{name: "restore blocked", kind: backupDecisionBlocked, blocker: backupBlockedByRestore},
		{name: "precondition blocked", kind: backupDecisionBlocked, blocker: backupBlockedByPrecondition},
		{name: "active job", kind: backupDecisionObserve},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := newTestClusterWithBackup("schedule", "default")
			cluster.Spec.Backup.Schedule = testEveryMinuteBackupSchedule
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			k8sClient := newTestClient(t, cluster)
			manager := newBackupManager(k8sClient)
			now := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
			next := now.Add(time.Minute)
			decision := backupDecision{
				kind: test.kind,
				observation: backupObservation{
					configured:          true,
					initialNextSchedule: next,
					scheduledTime:       next,
					now:                 now,
					blocker:             test.blocker,
					precondition:        &backupPreconditionError{message: "cluster is not initialized"},
				},
			}

			_, err := manager.applyBackupDecision(context.Background(), logr.Discard(), cluster,
				NewMetrics(cluster.Namespace, cluster.Name), decision)
			require.NoError(t, err)

			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &stored))
			require.NotNil(t, stored.Status.Backup.NextScheduledBackup)
			require.True(t, stored.Status.Backup.NextScheduledBackup.Time.Equal(next))

			// A later reconcile must use the persisted deadline, even after it becomes due.
			stored.Status.Initialized = true
			stored.Status.Phase = openbaov1alpha1.ClusterPhaseRunning
			stored.Status.CurrentVersion = stored.Spec.Version
			observation, err := manager.observeBackup(context.Background(), logr.Discard(), &stored, next)
			require.NoError(t, err)
			require.True(t, observation.due)
			require.True(t, observation.scheduledTime.Equal(next))
			require.Equal(t, backupDecisionCreate, decideBackup(observation).kind)
		})
	}
}

func TestPersistedBackupDeadlineUsesUTC(t *testing.T) {
	deadline := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, zone := range []*time.Location{time.FixedZone("west", -4*3600), time.FixedZone("east", 5*3600+45*60)} {
		t.Run(zone.String(), func(t *testing.T) {
			cluster := newTestClusterWithBackup("monthly", "default")
			cluster.Spec.Backup.Schedule = "0 0 1 * *"
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			// Model an API read on a non-UTC host without changing the process clock.
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(deadline.In(zone))
			manager := newBackupManager(newTestClient(t, cluster))
			for _, offset := range []time.Duration{-time.Second, 0, time.Second} {
				got, err := manager.observeBackup(t.Context(), logr.Discard(), cluster, deadline.Add(offset))
				require.NoError(t, err)
				require.Equal(t, offset >= 0, got.due)
				require.True(t, deadline.Equal(got.scheduledTime))
				require.True(t, deadline.AddDate(0, 1, 0).Equal(got.nextSchedule))
			}
		})
	}
}

func TestApplyBackupDecision_RefreshesScheduleWithoutReplacingHistory(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 15, 0, 0, time.UTC)
	for _, schedule := range []string{"0 * * * *", "0 18 * * *"} {
		t.Run(schedule, func(t *testing.T) {
			cluster := newTestClusterWithBackup("refresh-schedule", "default")
			cluster.Spec.Backup.Schedule = schedule
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(3 * time.Hour))
			cluster.Status.Backup.LastBackupName = "old-observation.snap"
			previous := cluster.DeepCopy()
			previous.Status.Backup.LastBackupName = "live-history.snap"
			previous.Status.Backup.RestoreTest = &openbaov1alpha1.RestoreTestStatus{
				LastSuccessTime: ptrToTime(now.Add(-time.Hour)),
			}
			previous.Status.Backup.Retention = &openbaov1alpha1.BackupRetentionStatus{
				Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Preserved"}},
			}
			previous.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "preserved"}
			k8sClient := newTestClient(t, previous)
			manager := newBackupManager(k8sClient)
			observation, err := manager.observeBackup(context.Background(), logr.Discard(), cluster, now)
			require.NoError(t, err)
			_, err = manager.applyBackupDecision(context.Background(), logr.Discard(), cluster,
				NewMetrics(cluster.Namespace, cluster.Name), decideBackup(observation))
			require.ErrorIs(t, err, errBackupObservationStale)
			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &stored))
			parsed, err := ParseSchedule(schedule)
			require.NoError(t, err)
			require.True(t, stored.Status.Backup.NextScheduledBackup.Time.Equal(parsed.Next(now)))
			previous.Status.Backup.NextScheduledBackup = stored.Status.Backup.NextScheduledBackup
			require.True(t, apiequality.Semantic.DeepEqual(previous.Status.Backup, stored.Status.Backup))
			require.Equal(t, previous.Status.UpgradeRequests, stored.Status.UpgradeRequests)
		})
	}
}

type scheduleClient struct {
	client.Client
	submitted []client.ObjectKey
}

func (c *scheduleClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		c.submitted = append(c.submitted, client.ObjectKeyFromObject(obj))
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestApplyBackupDecision_ConcurrentScheduleChangePreventsStaleCreate(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 15, 0, 0, time.UTC)
	for _, change := range []string{"cron", "deadline", "backup removed", "cluster replaced"} {
		t.Run(change, func(t *testing.T) {
			observed := newTestClusterWithBackup("concurrent-schedule", "default")
			observed.Spec.Backup.Schedule = testEveryMinuteBackupSchedule
			observed.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(-time.Minute))
			observed.Status.Backup.LastBackupName = "concurrent.snap"
			stored := observed.DeepCopy()
			stored.Status.Backup.RestoreTest = &openbaov1alpha1.RestoreTestStatus{LastSuccessTime: ptrToTime(now)}
			stored.Status.Backup.Retention = &openbaov1alpha1.BackupRetentionStatus{
				Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Preserved"}},
			}
			switch change {
			case "cron":
				stored.Spec.Backup.Schedule = "0 18 * * *"
			case "deadline":
				stored.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(time.Hour))
			case "backup removed":
				stored.Spec.Backup = nil
			case "cluster replaced":
				stored.UID = "replacement-uid"
			}
			k8sClient := &scheduleClient{Client: newTestClient(t, stored)}
			manager := newBackupManager(k8sClient)
			before := observed.DeepCopy()
			decision := decideBackup(backupObservation{
				configured: true, due: true, now: now,
				initialNextSchedule: observed.Status.Backup.NextScheduledBackup.Time,
				scheduledTime:       observed.Status.Backup.NextScheduledBackup.Time,
				nextSchedule:        now.Add(time.Minute),
			})
			require.Equal(t, backupDecisionCreate, decision.kind)
			result, err := manager.applyBackupDecision(t.Context(), logr.Discard(), observed,
				NewMetrics(observed.Namespace, observed.Name), decision)
			require.Empty(t, k8sClient.submitted)
			if stored.UID != before.UID {
				// Stop this pass before restore-test scheduling. A normal
				// schedule change only needs a fresh observation.
				require.ErrorContains(t, err, "cluster UID changed")
				require.Equal(t, before, observed)
				require.Zero(t, result.RequeueAfter)
			} else {
				require.ErrorIs(t, err, errBackupObservationStale)
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			}
			var after openbaov1alpha1.OpenBaoCluster
			require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(stored), &after))
			require.Equal(t, stored.UID, after.UID)
			require.True(t, apiequality.Semantic.DeepEqual(stored.Status.Backup, after.Status.Backup))
			require.Nil(t, after.Status.OperationLock)
			var jobs batchv1.JobList
			require.NoError(t, k8sClient.List(context.Background(), &jobs, client.InNamespace(stored.Namespace)))
			require.Empty(t, jobs.Items, "a stale decision must not create a backup Job")
		})
	}
}

func TestApplyBackupDecision_NewerReadBackDeadlinePreventsStaleCreate(t *testing.T) {
	now := time.Date(2026, 10, 23, 12, 15, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	newer := now.Add(2 * time.Hour)
	for _, tc := range []struct {
		name     string
		deadline time.Time
		history  string
		submit   bool
	}{
		{name: "unchanged", deadline: next, submit: true},
		{name: "deadline", deadline: newer},
		{name: "history", deadline: next, history: "newer-history.snap"},
		{name: "deadline and history", deadline: newer, history: "newer-history.snap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newTestClusterWithBackup("readback-schedule", "default")
			cluster.Spec.Backup.Schedule = testEveryMinuteBackupSchedule
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request-1"}
			cluster.Status.Backup.NextScheduledBackup = ptrToTime(now.Add(time.Hour))
			c := &scheduleClient{Client: newTestClient(t, cluster)}
			manager := newBackupManager(c)
			mutator := manager.adminOpsMutator
			readBack := false
			manager.WithAdminOpsStatusMutator(func(ctx context.Context, obj *openbaov1alpha1.OpenBaoCluster,
				mutate func(*openbaov1alpha1.OpenBaoCluster) error, ownership adminops.OwnershipPolicy,
			) error {
				if err := mutator(ctx, obj, mutate, ownership); err != nil || readBack {
					return err
				}
				// Interfere only after the schedule was written, before the caller sees it.
				live := &openbaov1alpha1.OpenBaoCluster{}
				key := client.ObjectKeyFromObject(obj)
				require.NoError(t, c.Get(ctx, key, live))
				require.True(t, obj.Status.Backup.NextScheduledBackup.Time.Equal(next))
				require.True(t, live.Status.Backup.NextScheduledBackup.Time.Equal(next))
				readBack = true
				live.Status.Backup.NextScheduledBackup = ptrToTime(tc.deadline)
				live.Status.Backup.LastBackupName = tc.history
				live.Status.Backup.RestoreTest = &openbaov1alpha1.RestoreTestStatus{LastSuccessTime: ptrToTime(now)}
				require.NoError(t, c.Status().Update(ctx, live))
				return c.Get(ctx, key, obj)
			})
			decision := decideBackup(backupObservation{
				configured: true, due: true, now: now, manualTriggerToken: "request-1",
				initialNextSchedule: next, scheduledTime: now, nextSchedule: next,
			})
			require.Equal(t, backupDecisionCreate, decision.kind)
			result, err := manager.applyBackupDecision(ctx, logr.Discard(), cluster,
				NewMetrics(cluster.Namespace, cluster.Name), decision)
			require.True(t, readBack)
			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), &stored))
			var jobs batchv1.JobList
			require.NoError(t, c.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
			if tc.submit {
				require.NoError(t, err)
				require.Len(t, jobs.Items, 1)
				require.Equal(t, []client.ObjectKey{client.ObjectKeyFromObject(&jobs.Items[0])}, c.submitted)
				require.Equal(t, "request-1", stored.Status.Backup.LastHandledManualTrigger)
				return
			}
			require.ErrorIs(t, err, errBackupObservationStale)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			require.True(t, stored.Status.Backup.NextScheduledBackup.Time.Equal(tc.deadline))
			require.Equal(t, tc.history, stored.Status.Backup.LastBackupName)
			require.NotNil(t, stored.Status.Backup.RestoreTest.LastSuccessTime)
			require.Equal(t, stored.Status.Backup, cluster.Status.Backup)
			require.Equal(t, "request-1", stored.Annotations[constants.AnnotationTriggerBackup])
			require.Nil(t, stored.Status.OperationLock)
			require.Empty(t, c.submitted)
			require.Empty(t, jobs.Items, "newer read-back status must prevent a stale backup Job")
		})
	}
}

func TestApplyBackupDecision_InitialSchedulePreservesLiveStatus(t *testing.T) {
	cluster := newTestClusterWithBackup("live-schedule", "default")
	stored := cluster.DeepCopy()
	next := time.Date(2026, 10, 13, 11, 0, 0, 0, time.UTC)
	stored.Status.Backup.NextScheduledBackup = ptrToTime(next)
	stored.Status.Backup.LastBackupName = "existing.snap"
	stored.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "keep-me"}
	k8sClient := newTestClient(t, stored)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(stored), stored))
	manager := newBackupManager(k8sClient)

	_, err := manager.applyBackupDecision(context.Background(), logr.Discard(), cluster,
		NewMetrics(cluster.Namespace, cluster.Name), backupDecision{
			kind: backupDecisionIdle,
			observation: backupObservation{
				configured:          true,
				initialNextSchedule: next.Add(time.Hour),
				scheduledTime:       next.Add(time.Hour),
				now:                 next.Add(-time.Hour),
			},
		})
	require.ErrorIs(t, err, errBackupObservationStale)

	var after openbaov1alpha1.OpenBaoCluster
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), &after))
	require.Equal(t, stored.Status.Backup, after.Status.Backup)
	require.Equal(t, stored.Status.UpgradeRequests, after.Status.UpgradeRequests)
}

func TestApplyBackupDecision_InitialScheduleWriteFailure(t *testing.T) {
	cluster := newTestClusterWithBackup("schedule-error", "default")
	writeErr := errors.New("status write failed")
	manager := newBackupManager(newTestClient(t, cluster)).WithAdminOpsStatusMutator(
		func(context.Context, *openbaov1alpha1.OpenBaoCluster,
			func(*openbaov1alpha1.OpenBaoCluster) error, adminops.OwnershipPolicy) error {
			return writeErr
		})
	now := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	result, err := manager.applyBackupDecision(context.Background(), logr.Discard(), cluster,
		NewMetrics(cluster.Namespace, cluster.Name), backupDecision{
			kind: backupDecisionIdle,
			observation: backupObservation{
				configured:          true,
				initialNextSchedule: now.Add(time.Minute),
				scheduledTime:       now.Add(time.Minute),
				now:                 now,
			},
		})
	require.ErrorIs(t, err, writeErr)
	require.Zero(t, result.RequeueAfter)
	require.Nil(t, cluster.Status.Backup.NextScheduledBackup)
}

func TestBackupRejectsScheduleWithoutFutureOccurrence(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "scheduled", true: "manual"}[manual], func(t *testing.T) {
			cluster := newTestClusterWithBackup("impossible-schedule", "default")
			cluster.Spec.Backup.Schedule = "0 0 31 2 *"
			cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			if manual {
				cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "pending"}
			}
			c := newTestClient(t, cluster)
			_, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.ErrorContains(t, err, "no future occurrence")
			var stored openbaov1alpha1.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &stored))
			require.Nil(t, stored.Status.OperationLock)
			var jobs batchv1.JobList
			require.NoError(t, c.List(t.Context(), &jobs, client.InNamespace(cluster.Namespace)))
			require.Empty(t, jobs.Items)
			if manual {
				require.Equal(t, "pending", stored.Annotations[constants.AnnotationTriggerBackup])
			}
		})
	}
}
