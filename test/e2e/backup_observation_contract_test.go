//go:build e2e

package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/backup"
)

func observedBackupFixture() (*api.OpenBaoCluster, *batchv1.Job) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "source-uid"}}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "backup", Namespace: cluster.Namespace, UID: "job-uid",
		Labels: backupJobLabels(cluster.Name),
		Annotations: map[string]string{
			constants.AnnotationOpenBaoOwnerUID: string(cluster.UID), backupKeyAnnotation: "snapshot-key",
		},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "OpenBaoCluster",
			Name: cluster.Name, UID: cluster.UID, Controller: ptr.To(true)}},
	}, Status: batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}}
	cluster.Status.Backup = &api.BackupStatus{LastBackupName: "snapshot-key", LastHandledManualTrigger: "manual-token"}
	return cluster, job
}

func TestE2EFixtureBackupSubmission(t *testing.T) {
	for _, test := range []struct {
		state    string
		writes   int
		accepted bool
	}{
		{"lost after consumption", 1, true},
		{"uncertain delivery", 1, false},
		{"replacement after conflict", 1, false},
		{"rejected then accepted", 2, true},
		{"failure after conflict", 1, false},
		{"different request pending", 0, false},
		{"source replaced", 0, false},
	} {
		t.Run(test.state, func(t *testing.T) {
			original, _ := observedBackupFixture()
			live := original.DeepCopy()
			live.ResourceVersion = "11"
			const token = "new-manual-trigger"
			if test.state == "different request pending" {
				live.Annotations = map[string]string{constants.AnnotationTriggerBackup: "another-request"}
			}
			if test.state == "source replaced" {
				live.UID = "another-source"
			}
			writes, checks := 0, 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					require.Equal(t, client.ObjectKeyFromObject(original), key)
					live.DeepCopyInto(obj.(*api.OpenBaoCluster))
					return nil
				},
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, p client.Patch, _ ...client.PatchOption) error {
					writes++
					require.Equal(t, writes, checks)
					body, err := p.Data(obj)
					require.NoError(t, err)
					require.JSONEq(t, `{"metadata":{"resourceVersion":"`+live.ResourceVersion+`","annotations":{"openbao.org/trigger-backup":"new-manual-trigger"}}}`, string(body))
					switch test.state {
					case "lost after consumption":
						live.Status.Backup.LastHandledManualTrigger = token
					case "replacement after conflict":
						live.UID = "another-source"
						return apierrors.NewConflict(api.GroupVersion.WithResource("openbaoclusters").GroupResource(), live.Name, errors.New("competing edit"))
					case "failure after conflict":
						live.Status.Backup.ConsecutiveFailures++
						return apierrors.NewConflict(api.GroupVersion.WithResource("openbaoclusters").GroupResource(), live.Name, errors.New("concurrent failed attempt"))
					case "rejected then accepted":
						if writes == 2 {
							return nil
						}
						live.ResourceVersion = "12"
						live.Status.Phase = "Running"
						live.Status.Backup.NextScheduledBackup = ptr.To(metav1.NewTime(time.Now()))
						return apierrors.NewConflict(api.GroupVersion.WithResource("openbaoclusters").GroupResource(), live.Name, errors.New("concurrent status"))
					}
					return errors.New("delivery unknown")
				},
			}).Build()
			err := patchManualBackupTrigger(t.Context(), c, original, token, func(source *api.OpenBaoCluster) error {
				if err := (backupObservation{cluster: original}).checkSource(source); err != nil {
					return err
				}
				checks++
				require.Equal(t, original.UID, source.UID)
				return nil
			})
			if test.accepted {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, test.writes, writes)
			require.Equal(t, test.writes, checks)
		})
	}
}

func TestE2EFixtureBackupHistory(t *testing.T) {
	source, _ := observedBackupFixture()
	o := backupObservation{cluster: source}
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"changed request": func(c *api.OpenBaoCluster) { c.Generation++ },
		"pending": func(c *api.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationTriggerBackup: "later"}
		},
		"reservation": func(c *api.OpenBaoCluster) {
			c.Status.ControllerState = &api.ClusterControllerState{Backup: &api.BackupOperationState{JobName: "other"}}
		},
		"intervening success": func(c *api.OpenBaoCluster) { c.Status.Backup.SuccessfulBackups++ },
		"last token":          func(c *api.OpenBaoCluster) { c.Status.Backup.LastHandledManualTrigger = "intervening-request" },
		"attempt":             func(c *api.OpenBaoCluster) { c.Status.Backup.LastAttemptTime = ptr.To(metav1.Now()) },
		"scheduled":           func(c *api.OpenBaoCluster) { c.Status.Backup.LastAttemptScheduledTime = ptr.To(metav1.Now()) },
		"key":                 func(c *api.OpenBaoCluster) { c.Status.Backup.LastBackupName = "different" },
	} {
		t.Run(name, func(t *testing.T) {
			live := source.DeepCopy()
			change(live)
			require.Error(t, o.checkSource(live))
		})
	}
}

func TestE2EFixtureBackupPoll(t *testing.T) {
	source, selected := observedBackupFixture()
	other := selected.DeepCopy()
	other.Name, other.UID = "conflict", "conflict-uid"
	foreign := selected.DeepCopy()
	foreign.OwnerReferences[0].UID = "unrelated"
	for _, tc := range []struct {
		name  string
		first []batchv1.Job
		reads int
	}{
		{"waiting", nil, 2},
		{"ambiguous", []batchv1.Job{*selected, *other}, 1},
		{"wrong owner", []batchv1.Job{*foreign}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				reads++
				jobs := list.(*batchv1.JobList)
				if reads == 1 {
					jobs.Items = tc.first
				} else {
					jobs.Items = []batchv1.Job{*selected}
				}
				return nil
			}}).Build()
			job, err := (backupObservation{cluster: source}).awaitJob(t.Context(), c, time.Millisecond, time.Second)
			require.Equal(t, tc.reads, reads)
			if tc.reads == 1 {
				require.Error(t, err)
				require.Nil(t, job)
				return
			}
			require.NoError(t, err)
			require.Equal(t, selected.UID, job.UID)
		})
	}
}

func TestE2EFixtureBackupObservationIgnoresEarlierSuccess(t *testing.T) {
	cluster, old := observedBackupFixture()
	scheme := runtime.NewScheme()
	require.NoError(t, batchv1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(old).Build()
	observation, err := captureBackupObservation(t.Context(), c, cluster)
	require.NoError(t, err)
	_, err = observation.newJob([]batchv1.Job{*old})
	require.ErrorContains(t, err, "no new backup Job")
	current := old.DeepCopy()
	current.Name, current.UID = "new-backup", "new-job-uid"
	current.Status = batchv1.JobStatus{}
	selected, err := observation.newJob([]batchv1.Job{*old, *current})
	require.NoError(t, err)
	require.Equal(t, current.UID, selected.UID, "an older success must not mask a new pending Job")
	observation.manualTrigger = "manual-token"
	require.ErrorContains(t, observation.successfulJob(selected, current, cluster), "has not succeeded")
}

func TestE2EFixtureBackupObservationRequiresOwnedUnambiguousJob(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*batchv1.Job)
	}{
		{"missing UID", func(j *batchv1.Job) { j.UID = "" }},
		{"other namespace", func(j *batchv1.Job) { j.Namespace = "foreign-namespace" }},
		{"missing object key", func(j *batchv1.Job) { delete(j.Annotations, backupKeyAnnotation) }},
		{"wrong owner annotation", func(j *batchv1.Job) { j.Annotations[constants.AnnotationOpenBaoOwnerUID] = "old-source" }},
		{"wrong controller UID", func(j *batchv1.Job) { j.OwnerReferences[0].UID = "old-source" }},
		{"missing controller reference", func(j *batchv1.Job) { j.OwnerReferences = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster, job := observedBackupFixture()
			test.change(job)
			_, err := (backupObservation{cluster: cluster}).newJob([]batchv1.Job{*job})
			require.Error(t, err)
		})
	}
	cluster, first := observedBackupFixture()
	second := first.DeepCopy()
	second.Name, second.UID = "second", "second-uid"
	_, err := (backupObservation{cluster: cluster}).newJob([]batchv1.Job{*first, *second})
	require.ErrorContains(t, err, "multiple new backup Jobs")
}

func TestE2EFixtureBackupCompletionPoll(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(*batchv1.Job, *api.OpenBaoCluster)
		wait  bool
	}{
		{"waiting for Job", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Status = batchv1.JobStatus{} }, true},
		{"status lag", func(_ *batchv1.Job, c *api.OpenBaoCluster) { c.Status.Backup = nil }, true},
		{"retention still active", func(_ *batchv1.Job, c *api.OpenBaoCluster) {
			c.Status.Backup.Retention = &api.BackupRetentionStatus{Active: &api.BackupRetentionRun{}}
		}, true},
		{"key changed then restored", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Annotations[backupKeyAnnotation] = "wrong-key" }, false},
		{"attempt changed then restored", func(j *batchv1.Job, _ *api.OpenBaoCluster) {
			j.Annotations["kubebao.org/backup-attempt"] = "stale-attempt"
		}, false},
		{"owner changed then restored", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.OwnerReferences = nil }, false},
		{"source replaced", func(_ *batchv1.Job, c *api.OpenBaoCluster) { c.UID = "replaced-source-uid" }, false},
		{"terminal failure", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Status.Conditions[0].Type = batchv1.JobFailed }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, job := observedBackupFixture()
			first, initial := job.DeepCopy(), source.DeepCopy()
			tc.first(first, initial)
			reads := 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				switch v := obj.(type) {
				case *batchv1.Job:
					reads++
					if reads == 1 {
						first.DeepCopyInto(v)
					} else {
						job.DeepCopyInto(v)
					}
				case *api.OpenBaoCluster:
					if reads == 1 {
						initial.DeepCopyInto(v)
					} else {
						source.DeepCopyInto(v)
					}
				}
				return nil
			}}).Build()
			observation := backupObservation{cluster: source, manualTrigger: "manual-token"}
			_, err := observation.awaitSuccess(t.Context(), c, job, time.Millisecond, time.Second)
			require.Equal(t, tc.wait, err == nil, "%v", err)
			require.Equal(t, tc.wait, reads == 2)
			require.LessOrEqual(t, reads, 2)
		})
	}
}

func TestE2EFixtureBackupCompletionRequiresPinnedIdentityAndResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*batchv1.Job, *api.OpenBaoCluster)
	}{
		{"replacement Job with the same name", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.UID = "replacement" }},
		{"pending Job", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Status = batchv1.JobStatus{} }},
		{"changed attempt", func(j *batchv1.Job, _ *api.OpenBaoCluster) {
			j.Annotations["kubebao.org/backup-attempt"] = "another-attempt"
		}},
		{"terminating Job", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.DeletionTimestamp = ptr.To(metav1.Now()) }},
		{"changed object key", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Annotations[backupKeyAnnotation] = "changed-key" }},
		{"stale source UID", func(_ *batchv1.Job, c *api.OpenBaoCluster) { c.UID = "replacement" }},
		{"stale backup result", func(_ *batchv1.Job, c *api.OpenBaoCluster) { c.Status.Backup.LastBackupName = "older-key" }},
		{"missing backup result", func(_ *batchv1.Job, c *api.OpenBaoCluster) { c.Status.Backup = nil }},
		{"another trigger", func(_ *batchv1.Job, c *api.OpenBaoCluster) {
			c.Status.Backup.LastHandledManualTrigger = "another-trigger"
		}},
		{"held source operation", func(_ *batchv1.Job, c *api.OpenBaoCluster) {
			c.Status.OperationLock = &api.OperationLockStatus{}
		}},
		{"active retention without a lock", func(_ *batchv1.Job, c *api.OpenBaoCluster) {
			c.Status.Backup.Retention = &api.BackupRetentionStatus{Active: &api.BackupRetentionRun{}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster, expected := observedBackupFixture()
			observation := backupObservation{cluster: cluster.DeepCopy(), manualTrigger: "manual-token"}
			current := expected.DeepCopy()
			require.NoError(t, observation.successfulJob(expected, current, cluster))
			test.change(current, cluster)
			require.Error(t, observation.successfulJob(expected, current, cluster))
		})
	}
}

func TestE2EFixtureManualBackupsCannotRaceAnAutomaticWindow(t *testing.T) {
	for _, now := range []time.Time{
		time.Date(2026, 10, 15, 11, 25, 0, 0, time.UTC),
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.FixedZone("local", 7200)),
	} {
		schedule, err := backup.ParseSchedule(manualBackupSchedule(now))
		require.NoError(t, err)
		next := schedule.Next(now.UTC())
		require.Equal(t, now.UTC().Add(12*time.Hour).Truncate(time.Minute), next)
		require.Greater(t, next.Sub(now), time.Hour, "the 40-minute suite must not consume a scheduled window")
	}
}

func TestE2EFixtureFailedBackup(t *testing.T) {
	record := func(key string, successes int64, failures int32) *api.OpenBaoCluster {
		b := &api.BackupStatus{LastBackupName: key, SuccessfulBackups: successes, ConsecutiveFailures: failures, LatestSnapshot: &api.BackupSnapshotSummary{Digest: key}}
		if failures != 0 {
			b.LastFailureReason = "JobFailed"
		}
		return &api.OpenBaoCluster{Status: api.OpenBaoClusterStatus{Backup: b}}
	}
	idle, failed, recovered := record("first", 1, 0), record("first", 1, 1), record("second", 2, 0)
	lostSnapshot, uncleared := record("first", 1, 1), record("second", 2, 0)
	lostSnapshot.Status.Backup.LatestSnapshot = nil
	uncleared.Status.Backup.LastFailureReason = "JobFailed"
	for name, tc := range map[string]struct {
		updates []*api.OpenBaoCluster
		ok      bool
	}{
		"one failure, then a success": {[]*api.OpenBaoCluster{idle, failed, failed, recovered, recovered}, true},
		"counted twice":               {[]*api.OpenBaoCluster{idle, failed, record("first", 1, 2)}, false},
		"failure forgotten":           {[]*api.OpenBaoCluster{failed, idle}, false},
		"snapshot lost":               {[]*api.OpenBaoCluster{idle, lostSnapshot}, false},
		"success without a failure":   {[]*api.OpenBaoCluster{idle, recovered}, false},
		"failure not cleared":         {[]*api.OpenBaoCluster{failed, uncleared}, false},
		"older snapshot returns":      {[]*api.OpenBaoCluster{failed, recovered, failed}, false},
		"status lost":                 {[]*api.OpenBaoCluster{failed, {}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := failedBackup{before: *idle.Status.Backup}
			var err error
			for _, update := range tc.updates {
				require.NoError(t, err, "only the last update may be wrong")
				err = f.observe(update)
			}
			require.Equal(t, tc.ok, err == nil, "%v", err)
		})
	}
}
