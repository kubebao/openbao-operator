//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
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

func TestE2EFixtureBackupPods(t *testing.T) {
	_, job := observedBackupFixture()
	worker := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: job.Namespace,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		Labels:          map[string]string{batchv1.JobNameLabel: job.Name}}}
	extra := worker.DeepCopy()
	extra.Name, extra.Labels = "second", nil
	unrelated := worker.DeepCopy()
	unrelated.Name, unrelated.OwnerReferences = "foreign", nil
	outside := worker.DeepCopy()
	outside.Namespace = "outside"
	c := fake.NewClientBuilder().WithObjects(worker, extra, unrelated, outside).Build()
	pods, err := listBackupPods(t.Context(), c, job)
	require.NoError(t, err)
	var owned []string
	for i := range pods {
		require.Equal(t, job.Namespace, pods[i].Namespace)
		if metav1.IsControlledBy(&pods[i], job) {
			owned = append(owned, pods[i].Name)
		}
	}
	require.ElementsMatch(t, []string{"worker", "second"}, owned)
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

func TestE2EFixtureBackupReconcile(t *testing.T) {
	const replacedCase = "replaced"
	source, _ := observedBackupFixture()
	source.ResourceVersion = "19"
	o := backupObservation{cluster: source, manualTrigger: "frozen"}
	for _, name := range []string{"pending", "consumed", "overtaken", replacedCase, "unconfirmed"} {
		t.Run(name, func(t *testing.T) {
			live := source.DeepCopy()
			live.Status.Backup.LastHandledManualTrigger = o.manualTrigger
			switch name {
			case "pending":
				live.Annotations = map[string]string{constants.AnnotationTriggerBackup: o.manualTrigger}
				live.Status.Backup = nil
			case replacedCase:
				live.UID = "replacement-source"
			case "overtaken":
				live.Annotations = map[string]string{constants.AnnotationTriggerBackup: "superseded"}
			}
			writes := 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					live.DeepCopyInto(obj.(*api.OpenBaoCluster))
					return nil
				},
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, p client.Patch, _ ...client.PatchOption) error {
					writes++
					body, err := p.Data(obj)
					require.NoError(t, err)
					require.JSONEq(t, `{"metadata":{"resourceVersion":"19","annotations":{"e2e.openbao.org/reconcile-trigger":"frozen"}}}`, string(body))
					if name == "unconfirmed" {
						return errors.New("unknown delivery")
					}
					return nil
				},
			}).Build()
			err := o.requestReconcile(t.Context(), c)
			require.Equal(t, name == "pending" || name == "consumed", err == nil, "%v", err)
			require.Equal(t, name == "overtaken" || name == replacedCase, writes == 0)
			require.LessOrEqual(t, writes, 1)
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
	current.Status.Succeeded = 0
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
			_, _, err := observation.awaitSuccess(t.Context(), c, job, time.Millisecond, time.Second)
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
		{"pending Job", func(j *batchv1.Job, _ *api.OpenBaoCluster) { j.Status.Succeeded = 0 }},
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

func TestE2EFixtureBackupPolicyEdit(t *testing.T) {
	catalog, err := os.ReadFile("catalog/cases.json")
	require.NoError(t, err)
	var cases []journey.Registration
	require.NoError(t, json.Unmarshal(catalog, &cases))
	for i := range cases {
		cases[i].Selected = cases[i].ID == journey.ScheduledS3
	}
	plan, err := journey.PlanCases(cases)
	require.NoError(t, err)
	source, _ := observedBackupFixture()
	source.Spec.Backup = &api.BackupSchedule{Schedule: "0 1 * * *"}
	source.Generation, source.ResourceVersion = 4, "17"
	policy := source.Spec.Backup.DeepCopy()
	policy.Schedule = "0 6 * * *"
	for _, tc := range []struct {
		name   string
		action journey.Action
		writes int
		wantOK bool
	}{
		{"matched after lost reply", journey.SetDailyDeadline, 1, true},
		{"matching edit on another generation", journey.SetDailyDeadline, 1, false},
		{"different schedule", journey.AdvanceDeadline, 1, false},
		{"intervening attempt", journey.AdvanceDeadline, 0, false},
		{"unplanned action", journey.RequestUpgrade, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, err := plan.BeginCase(journey.ScheduledS3, string(source.UID))
			require.NoError(t, err)
			writes := 0
			live := source.DeepCopy()
			if tc.name == "intervening attempt" {
				live.Status.Backup.ConsecutiveFailures++
			}
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					live.DeepCopyInto(obj.(*api.OpenBaoCluster))
					return nil
				},
				Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, p client.Patch, _ ...client.PatchOption) error {
					writes++
					body, err := p.Data(obj)
					require.NoError(t, err)
					require.JSONEq(t, `{"metadata":{"resourceVersion":"17"},"spec":{"backup":{"schedule":"0 6 * * *"}}}`, string(body))
					live.Generation++
					if tc.name == "matching edit on another generation" {
						live.Generation++
					}
					if tc.name != "different schedule" {
						live.Spec.Backup = policy.DeepCopy()
					}
					return errors.New("lost policy reply")
				},
			}).Build()
			err = (backupObservation{cluster: source}).editPolicy(t.Context(), c, policy, run, tc.action)
			require.Equal(t, tc.writes, writes)
			require.Equal(t, tc.wantOK, err == nil, "%v", err)
		})
	}
}

func TestE2EFixturePolicyBeforeTrigger(t *testing.T) {
	source, _ := observedBackupFixture()
	source.Generation = 4
	source.Spec.Backup = &api.BackupSchedule{Retention: &api.BackupRetention{MaxCount: 7}}
	policy := source.Spec.Backup.DeepCopy()
	policy.Retention.MaxCount = 1
	expected := (backupObservation{cluster: source}).afterPolicy(policy)
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"accepted policy":     nil,
		"replaced source":     func(c *api.OpenBaoCluster) { c.UID += "-replaced" },
		"deleting source":     func(c *api.OpenBaoCluster) { c.DeletionTimestamp = ptr.To(metav1.Now()) },
		"changed schedule":    func(c *api.OpenBaoCluster) { c.Spec.Backup.Schedule = "0 5 * * *" },
		"lost history":        func(c *api.OpenBaoCluster) { c.Status.Backup = nil },
		"restored after edit": func(c *api.OpenBaoCluster) { c.Generation += 2 },
		"wrong frozen count":  func(c *api.OpenBaoCluster) { c.Spec.Backup.Retention.MaxCount = 7 },
		"intervening attempt": func(c *api.OpenBaoCluster) { c.Status.Backup.ConsecutiveFailures++ },
	} {
		t.Run(name, func(t *testing.T) {
			live := source.DeepCopy()
			live.Generation = 5
			live.Spec.Backup = policy.DeepCopy()
			live.Status.Backup.NextScheduledBackup = ptr.To(metav1.NewTime(time.Unix(7200, 0)))
			if change != nil {
				change(live)
			}
			err := expected.checkSource(live)
			require.Equal(t, change == nil, err == nil, "%v", err)
		})
	}
}

func TestE2EFixtureBackupCredentials(t *testing.T) {
	const (
		lostReply = "lost reply"
		repair    = "repair"
	)
	original := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "manual", Namespace: "tenant", UID: "manual-id", ResourceVersion: "18"},
		Data: map[string][]byte{"fixture": []byte("original")}}
	broken := original.DeepCopy()
	broken.Data["fixture"] = []byte("injected")
	for _, name := range []string{repair, "already repaired", "replaced", "unrelated edit", "authorization lost", lostReply} {
		t.Run(name, func(t *testing.T) {
			live := broken.DeepCopy()
			var authorize func() error
			switch name {
			case "already repaired":
				live = original.DeepCopy()
			case "replaced":
				live.UID = "new-secret"
			case "unrelated edit":
				live.Data["another"] = []byte("owner")
			case "authorization lost":
				authorize = func() error { return errors.New("source changed") }
			}
			writes := 0
			c := fake.NewClientBuilder().WithObjects(live).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					body, err := patch.Data(obj)
					require.NoError(t, err)
					require.JSONEq(t, `{"metadata":{"resourceVersion":"18"},"data":{"fixture":"b3JpZ2luYWw="}}`, string(body))
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if name == lostReply {
						return errors.New("ambiguous response")
					}
					return nil
				},
			}).Build()
			source := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: original.Namespace}}
			source.Spec.Backup = &api.BackupSchedule{Target: api.BackupTarget{CredentialsSecretRef: &corev1.LocalObjectReference{Name: original.Name}}}
			err := checkBackupCredentials(t.Context(), c, source, broken)
			require.Equal(t, name == repair || name == lostReply || name == "authorization lost", err == nil)
			err = editBackupCredentials(t.Context(), c, broken, original, authorize)
			require.Equal(t, name == repair || name == "already repaired", err == nil, "%v", err)
			if name == lostReply {
				require.NoError(t, editBackupCredentials(t.Context(), c, broken, original, nil))
			}
			require.Equal(t, name == repair || name == lostReply, writes == 1)
			require.LessOrEqual(t, writes, 1)
			if err == nil || name == lostReply {
				require.NoError(t, checkBackupCredentials(t.Context(), c, source, original))
				source.Spec.Backup.Target.CredentialsSecretRef.Name = "other-source"
				require.Error(t, checkBackupCredentials(t.Context(), c, source, original))
			}
		})
	}
}

func TestE2EFixtureScheduledIsolation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	scheduled, _ := observedBackupFixture()
	manual := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "manual", UID: "manual-uid", Namespace: scheduled.Namespace}}
	want := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "scheduled", UID: "scheduled-uid", Namespace: scheduled.Namespace}}
	scheduled.Spec.Backup = &api.BackupSchedule{Target: api.BackupTarget{CredentialsSecretRef: &corev1.LocalObjectReference{Name: want.Name}}}
	for name, change := range map[string]func(*api.OpenBaoCluster, *corev1.Secret){
		"deadline edit": nil,
		"deleting source": func(c *api.OpenBaoCluster, _ *corev1.Secret) {
			c.Finalizers = []string{"example.org/hold"}
			c.DeletionTimestamp = ptr.To(metav1.Now())
		},
		"replacement source": func(c *api.OpenBaoCluster, _ *corev1.Secret) { c.UID = "other-uid" },
		"manual reference": func(c *api.OpenBaoCluster, _ *corev1.Secret) {
			c.Spec.Backup.Target.CredentialsSecretRef.Name = manual.Name
		},
		"reference removed":       func(c *api.OpenBaoCluster, _ *corev1.Secret) { c.Spec.Backup.Target.CredentialsSecretRef = nil },
		"replacement credentials": func(_ *api.OpenBaoCluster, s *corev1.Secret) { s.UID = "replacement-scheduled-secret" },
	} {
		t.Run(name, func(t *testing.T) {
			live, secret := scheduled.DeepCopy(), want.DeepCopy()
			live.Generation++
			live.Spec.Backup.Schedule = "*/15 * * * *"
			if change != nil {
				change(live, secret)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live, secret).Build()
			err := checkScheduledIsolation(t.Context(), c, scheduled, want, manual)
			require.Equal(t, change == nil, err == nil, "%v", err)
			if change == nil {
				sameName, sameUID := manual.DeepCopy(), manual.DeepCopy()
				sameName.Name, sameUID.UID = want.Name, want.UID
				require.Error(t, checkScheduledIsolation(t.Context(), c, scheduled, want, sameName))
				require.Error(t, checkScheduledIsolation(t.Context(), c, scheduled, want, sameUID))
			}
		})
	}
}

func TestE2EFixtureScheduledBackupRetainsRealCronDelayAndFreshState(t *testing.T) {
	for _, now := range []time.Time{
		time.Date(2026, 10, 15, 12, 10, 0, 0, time.FixedZone("local", 7200)),
		time.Date(2026, 12, 31, 23, 58, 59, 0, time.UTC),
	} {
		source, _ := observedBackupFixture()
		source.Annotations = map[string]string{constants.AnnotationTriggerBackup: "old-trigger"}
		source.Spec.Replicas = 3
		source.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
		source.Spec.Backup = &api.BackupSchedule{Schedule: "*/5 * * * *"}
		scheduled, deadline := newScheduledBackupCluster(source, now)
		require.GreaterOrEqual(t, deadline.Sub(now), 2*time.Minute)
		require.LessOrEqual(t, deadline.Sub(now), 3*time.Minute)
		require.Empty(t, scheduled.UID)
		require.Empty(t, scheduled.Annotations)
		require.Nil(t, scheduled.Status.Backup)
		require.Equal(t, int32(1), scheduled.Spec.Replicas)
		require.Nil(t, scheduled.Spec.ReadReplicas)
		require.Equal(t, source.Namespace, scheduled.Namespace)
		schedule, err := backup.ParseSchedule(scheduled.Spec.Backup.Schedule)
		require.NoError(t, err)
		require.Equal(t, deadline, schedule.Next(now.UTC()), "the cron expression must retain the real deadline")
		scheduled.Spec.Backup.Schedule = "changed"
		require.Equal(t, "*/5 * * * *", source.Spec.Backup.Schedule, "fixture inputs must be independent")
		require.Equal(t, types.UID("source-uid"), source.UID)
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

func TestE2EFixtureScheduledBackupRequiresBeforeAndAfterDeadlineWitnesses(t *testing.T) {
	deadline := time.Date(2026, 10, 15, 12, 3, 0, 0, time.UTC)
	cluster := &api.OpenBaoCluster{Status: api.OpenBaoClusterStatus{Backup: &api.BackupStatus{
		NextScheduledBackup: ptr.To(metav1.NewTime(deadline)),
	}}}
	require.NoError(t, validateInitialBackupSchedule(cluster, deadline, deadline.Add(-time.Minute)))
	require.Error(t, validateInitialBackupSchedule(cluster, deadline, deadline))
	require.Error(t, validateInitialBackupSchedule(cluster, deadline.Add(time.Minute), deadline.Add(-time.Minute)))
	require.Error(t, validateScheduledBackupAttempt(cluster, deadline))
	cluster.Status.Backup.LastAttemptTime = ptr.To(metav1.NewTime(deadline.Add(-time.Second)))
	cluster.Status.Backup.LastAttemptScheduledTime = ptr.To(metav1.NewTime(deadline))
	require.Error(t, validateInitialBackupSchedule(cluster, deadline, deadline.Add(-time.Minute)))
	require.Error(t, validateScheduledBackupAttempt(cluster, deadline), "an early attempt cannot prove the real cron deadline")
	cluster.Status.Backup.LastAttemptTime = ptr.To(metav1.NewTime(deadline.Add(time.Second)))
	require.NoError(t, validateScheduledBackupAttempt(cluster, deadline))
	cluster.Status.Backup.LastAttemptScheduledTime = ptr.To(metav1.NewTime(deadline.Add(time.Minute)))
	require.Error(t, validateScheduledBackupAttempt(cluster, deadline), "the original persisted deadline must be used")
	cluster.Status.Backup.LastAttemptScheduledTime = ptr.To(metav1.NewTime(deadline))
	cluster.Status.Backup.LastHandledManualTrigger = "manual"
	require.Error(t, validateScheduledBackupAttempt(cluster, deadline))
	cluster.Status.Backup.LastHandledManualTrigger = ""
	cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "manual"}
	require.Error(t, validateScheduledBackupAttempt(cluster, deadline))
}

func TestE2EFixtureBackupProgressEvidenceIsBoundedAndSafe(t *testing.T) {
	phase := "backup progress: phase=upload status=running elapsed=30s bytes=0 waiting_for=storage last_completed=snapshot"
	logs := "findLeader: Checking pod source-0 at https://source-0.tenant.svc:8200\n" +
		strings.Repeat(phase+"\n", 2*maxBackupProgressLines) +
		"Backup completed successfully: snapshot-key (size: 17 bytes)\n"
	lines := backupProgressLines(logs)
	require.Len(t, lines, maxBackupProgressLines)
	for _, line := range lines {
		require.Equal(t, phase, line)
	}
	require.Empty(t, backupProgressLines(""))

	for _, line := range []string{
		"phase=leader_discovery status=started",
		"phase=authentication status=completed elapsed=0s",
		"phase=snapshot status=completed elapsed=1m2.345s bytes=17",
		"phase=upload status=failed elapsed=12ms bytes=0",
		"phase=object_metadata status=running elapsed=1h0m30s last_completed=upload",
	} {
		require.Equal(t, []string{"backup progress: " + line}, backupProgressLines("backup progress: "+line+"\n"))
	}
	for _, line := range []string{
		"phase=secret-key status=started",
		"phase=upload status=started secret-key",
		"phase=upload status=failed elapsed=30s error=secret-key",
		"phase=upload status=running elapsed=30s bytes=0 waiting_for=192.0.2.1 last_completed=snapshot",
		"phase=object_metadata status=running elapsed=30s last_completed=secret-key",
		"phase=upload status=completed elapsed=30s bytes=" + strings.Repeat("9", 20),
		"secret-key",
	} {
		require.Empty(t, backupProgressLines("backup progress: "+line+"\n"), line)
	}
	require.Empty(t, backupProgressLines("backup progress: phase=upload status=completed elapsed=30s bytes=1"),
		"the log limit can cut the last line")

	pods := []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "secret-pod"},
		Status: corev1.PodStatus{PodIP: "192.0.2.1", ContainerStatuses: []corev1.ContainerStatus{
			{Name: "rustfs", RestartCount: 2, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "secret message"}},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", Message: "secret message"}}},
			{Name: "other", Ready: true, RestartCount: 9},
			{Name: "rustfs", State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "secret address"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		}},
	}}
	require.Equal(t, "backend=storage pods=2 ready=0 restarts=2 reasons=[CrashLoopBackOff OOMKilled other]",
		backendState("storage", "rustfs", pods, nil))
	require.Equal(t, "backend=storage state=unavailable",
		backendState("storage", "rustfs", nil, errors.New("secret address")))
}

func TestE2EFixtureOperationLockCollectsEvidenceBeforeTeardown(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "upgrade_operation_lock_test.go", nil, 0)
	require.NoError(t, err)
	callTo := func(node ast.Node, name string) *ast.CallExpr {
		var found *ast.CallExpr
		ast.Inspect(node, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && found == nil {
				if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == name {
					found = call
				}
			}
			return found == nil
		})
		return found
	}
	require.Nil(t, callTo(file, "AfterAll"), "AfterAll runs before the last spec collects its evidence")
	setup := callTo(file, "BeforeAll")
	require.NotNil(t, setup)
	first := setup.Args[0].(*ast.FuncLit).Body.List[0]
	cleanup := callTo(first, "DeferCleanup")
	require.NotNil(t, cleanup, "register the fixture cleanup before any setup can fail")
	require.NotNil(t, callTo(cleanup, "cleanupUpgradeFixture"))
}
