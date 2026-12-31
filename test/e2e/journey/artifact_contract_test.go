package journey

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/stretchr/testify/require"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type uploadFixture struct {
	prior, recorded *api.OpenBaoCluster
	job             *batch.Job
	pods            []core.Pod
}

func successfulUpload(t *testing.T) uploadFixture {
	t.Helper()
	at := metav1.NewTime(time.Date(2026, 1, 1, 1, 2, 3, 0, time.UTC))
	before := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "source-id"}}
	before.Spec.Backup = &api.BackupSchedule{Target: api.BackupTarget{Provider: "s3", Bucket: "source-bucket", Endpoint: "http://store"}}
	before.Status.Backup = &api.BackupStatus{SuccessfulBackups: 1, LastBackupName: "earlier"}
	current := before.DeepCopy()
	summary := api.BackupSnapshotSummary{Digest: "sha256:" + strings.Repeat("b", 64), Size: 456, Version: "2.7.4", ClusterID: "native-id"}
	current.Status.Backup = &api.BackupStatus{SuccessfulBackups: 2, LastBackupName: "selected", LastBackupSize: 456,
		LastAttemptTime: &at, LastAttemptScheduledTime: at.DeepCopy(), LastHandledManualTrigger: "requested", LatestSnapshot: &summary}
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "backup", Namespace: "tenant", UID: "selected-job",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(current, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations: map[string]string{"openbao.org/owner-uid": "source-id", "openbao.org/backup-key": "selected",
			"kubebao.org/backup-attempt": `{"manualTrigger":"requested","time":"2026-01-01T01:02:03.123Z","scheduledTime":"2026-01-01T01:02:03Z"}`}},
		Status: batch.JobStatus{Succeeded: 1, Conditions: []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}}}
	job.Spec.Template.Spec.Containers = []core.Container{{Name: "backup", Env: []core.EnvVar{
		{Name: "BACKUP_KEY", Value: "selected"}, {Name: "BACKUP_PROVIDER", Value: "s3"}, {Name: "BACKUP_BUCKET", Value: "source-bucket"}, {Name: "BACKUP_ENDPOINT", Value: "http://store"},
	}}}
	pod := executorPod(job.Name, "executor", job.UID)
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Status.Phase = core.PodSucceeded
	end := pod.Status.ContainerStatuses[0].State.Terminated
	data, err := json.Marshal(summary)
	require.NoError(t, err)
	end.ExitCode, end.Message = 0, string(data)
	return uploadFixture{prior: before, recorded: current, job: job, pods: []core.Pod{pod}}
}

func backupPlan(ids ...string) (*Plan, error) {
	cases := make([]Registration, 0, len(ids))
	for _, id := range ids {
		cases = append(cases, Registration{id, true})
	}
	return PlanCases(withFilteredCases(cases...))
}

func TestBackupOrder(t *testing.T) {
	for _, ids := range [][]string{
		{AzureRestore}, {AzureRetention}, {AzureSmoke, AzureRestore, AzureRetention}, {AzureRetention, AzureSmoke, AzureRestore},
	} {
		_, err := backupPlan(ids...)
		require.ErrorContains(t, err, "requires earlier case")
	}
}

func TestAzureRestoreSource(t *testing.T) {
	for _, retention := range []bool{false, true} {
		ids := []string{AzureSmoke, AzureRestore}
		if retention {
			ids = []string{AzureSmoke, AzureRetention, AzureRestore}
		}
		t.Run(ids[1], func(t *testing.T) {
			p, err := backupPlan(ids...)
			require.NoError(t, err)
			var history Backups
			f := successfulAzureUpload(t)
			original, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
			require.NoError(t, err)
			want := original
			for _, id := range ids[:len(ids)-1] {
				run, err := p.BeginCase(id, "source-id")
				require.NoError(t, err)
				step, err := history.Start(run)
				require.NoError(t, err)
				if id == AzureRetention {
					require.Equal(t, original, step.Source())
					require.NoError(t, step.Permit(LimitRetention, "source-id"))
					want.JobUID, want.PodUID, want.Key, want.Trigger = "retained-job", "retained-pod", "retained-key", "retention-trigger"
					f.recorded.Status.Backup.LastBackupName, f.recorded.Status.Backup.LastHandledManualTrigger = want.Key, want.Trigger
				}
				require.NoError(t, step.Request(f.recorded, want.Trigger))
				require.NoError(t, step.Uploaded(f.recorded, want))
				_, err = p.BeginCase(AzureRestore, "source-id")
				require.Error(t, err, "cannot consume a pending producer")
				require.NoError(t, run.Finalize(step.Check))
			}
			_, err = p.BeginCase(AzureRestore, "wrong-cluster")
			require.Error(t, err)
			run, err := p.BeginCase(AzureRestore, "source-id")
			require.NoError(t, err)
			step, err := history.Start(run)
			require.NoError(t, err)
			require.Equal(t, want, step.Source())
			request := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Name: "restore-artifact", Namespace: "tenant"}}
			request.Spec.Cluster = "source"
			request.Spec.Source = api.RestoreSource{Target: f.recorded.Spec.Backup.Target, Key: want.Key}
			wrong := request.DeepCopy()
			wrong.Spec.Source.Key = "different-key"
			require.Error(t, step.Submit(f.recorded, wrong))
			wrong = request.DeepCopy()
			wrong.Spec.Source.Target.Azure.Container = "different-container"
			require.Error(t, step.Submit(f.recorded, wrong))
			require.NoError(t, step.Submit(f.recorded, request))
			require.Error(t, step.Submit(f.recorded, request))
			require.NoError(t, step.Permit(ResumeRestore, "source-id"))
			require.Error(t, run.Finalize(step.Check), "permission cannot replace the observed recovery")
			_, err = (&Backups{}).Start(run)
			require.Error(t, err, "same UID and plan, other provider installation")
		})
	}
}

func TestBackupAttemptIsolation(t *testing.T) {
	f := successfulAzureUpload(t)
	upload, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	for _, name := range []string{"omitted upload", "wrong token", "different cluster", "duplicate upload", "changed on conflict", "stale current status"} {
		t.Run(name, func(t *testing.T) {
			p, err := backupPlan(AzureSmoke, AzureRestore)
			require.NoError(t, err)
			var history Backups
			run, err := p.BeginCase(AzureSmoke, "source-id")
			require.NoError(t, err)
			step, err := history.Start(run)
			require.NoError(t, err)
			require.NoError(t, step.Request(f.prior, "requested"))
			current, receipt := f.recorded.DeepCopy(), upload
			switch name {
			case "wrong token":
				receipt.Trigger = "other-attempt"
				current.Status.Backup.LastHandledManualTrigger = receipt.Trigger
			case "different cluster":
				receipt.ClusterUID = "other-cluster"
				current.UID = receipt.ClusterUID
			case "duplicate upload":
				require.NoError(t, step.Uploaded(current, receipt))
			case "changed on conflict":
				require.Error(t, step.Request(f.prior, "second-attempt"))
			case "stale current status":
				current.Status.Backup.LastBackupName = "preceding"
			}
			if name != "omitted upload" {
				_ = step.Uploaded(current, receipt)
			}
			require.Error(t, run.Finalize(step.Check))
			_, err = p.BeginCase(AzureRestore, "source-id")
			require.Error(t, err)
		})
	}
}

func TestDistinctBackups(t *testing.T) {
	f := successfulUpload(t)
	first, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	next := first
	next.JobUID, next.PodUID, next.Key, next.Trigger = "second-job", "second-pod", "new-key", "second-trigger"
	require.NoError(t, next.Follows(first))
	for name, change := range map[string]func(*Artifact){
		"source":                      func(a *Artifact) { a.ClusterUID = "different" },
		"destination":                 func(a *Artifact) { a.store.bucket = "other-bucket" },
		"job":                         func(a *Artifact) { a.JobUID = first.JobUID },
		"pod":                         func(a *Artifact) { a.PodUID = first.PodUID },
		"key":                         func(a *Artifact) { a.Key = first.Key },
		"trigger":                     func(a *Artifact) { a.Trigger = first.Trigger },
		"scheduled instead of manual": func(a *Artifact) { a.Trigger = "" },
	} {
		t.Run(name, func(t *testing.T) { copy := next; change(&copy); require.Error(t, copy.Follows(first)) })
	}
	first.Trigger, next.Trigger = "", ""
	require.NoError(t, next.Follows(first))
	require.Error(t, Artifact{}.Follows(first))
	require.Error(t, next.Follows(Artifact{}))
}

func TestBackupProducer(t *testing.T) {
	for name, change := range map[string]func(uploadFixture){
		"prior UID":                 func(f uploadFixture) { f.prior.UID = "old-source" },
		"stale key despite trigger": func(f uploadFixture) { f.prior.Status.Backup.LastBackupName = "selected" },
		"same count":                func(f uploadFixture) { f.recorded.Status.Backup.SuccessfulBackups-- },
		"two successes":             func(f uploadFixture) { f.recorded.Status.Backup.SuccessfulBackups++ },
		"receipt from another request": func(f uploadFixture) {
			a := f.job.Annotations
			a["kubebao.org/backup-attempt"] = strings.Replace(a["kubebao.org/backup-attempt"], "requested", "other", 1)
		},
		"scheduled time": func(f uploadFixture) { f.recorded.Status.Backup.LastAttemptScheduledTime = nil },
		"different attempt": func(f uploadFixture) {
			f.recorded.Status.Backup.LastAttemptTime.Time = f.recorded.Status.Backup.LastAttemptTime.Add(time.Second)
		},
		"no terminal condition": func(f uploadFixture) { f.job.Status.Conditions = nil },
		"annotation only":       func(f uploadFixture) { f.job.Annotations["openbao.org/backup-key"] = "another-key" },
		"template key":          func(f uploadFixture) { f.job.Spec.Template.Spec.Containers[0].Env[0].Value = "other-object" },
		"Pod key":               func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[0].Value = "other-object" },
		"foreign bucket":        func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[2].Value = "different-bucket" },
		"projected key":         func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[0].ValueFrom = &core.EnvVarSource{} },
		"missing key":           func(f uploadFixture) { c := &f.pods[0].Spec.Containers[0]; c.Env = c.Env[1:] },
		"duplicate key":         func(f uploadFixture) { c := &f.pods[0].Spec.Containers[0]; c.Env = append(c.Env, c.Env[0]) },
		"wrong executor":        func(f uploadFixture) { f.pods[0].Spec.Containers[0].Name = "sidecar" },
		"foreign Pod":           func(f uploadFixture) { f.pods[0].OwnerReferences[0].Name = "different-job" },
		"unknown executor":      func(f uploadFixture) { f.pods[0].UID = "" },
		"failed executor":       func(f uploadFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 },
		"missing result":        func(f uploadFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated.Message = "{}" },
		"same size other bytes": func(f uploadFixture) {
			f.recorded.Status.Backup.LatestSnapshot.Digest = "sha256:" + strings.Repeat("d", 64)
		},
		"other native source": func(f uploadFixture) { f.recorded.Status.Backup.LatestSnapshot.ClusterID = "wrong" },
		"wrong version":       func(f uploadFixture) { f.recorded.Status.Backup.LatestSnapshot.Version = "2.7.3" },
		"latest size":         func(f uploadFixture) { f.recorded.Status.Backup.LatestSnapshot.Size++ },
		"recorded size":       func(f uploadFixture) { f.recorded.Status.Backup.LastBackupSize++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := successfulUpload(t)
			observed, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
			require.NoError(t, err)
			require.Equal(t, "selected", observed.Key)
			require.Equal(t, f.pods[0].UID, observed.PodUID)
			change(f)
			_, err = CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
			require.Error(t, err)
		})
	}
}

func TestBackupExecutorIsUnique(t *testing.T) {
	f := successfulUpload(t)
	another := f.pods[0].DeepCopy()
	another.UID = "other-executor"
	pods := append(f.pods, *another)
	_, err := CaptureBackup(f.prior, f.recorded, f.job, pods, "requested")
	require.Error(t, err)
	pods[1].OwnerReferences[0].UID = "unrelated-owner"
	a, err := CaptureBackup(f.prior, f.recorded, f.job, pods, "requested")
	require.NoError(t, err)
	f.recorded.Status.Backup.LatestSnapshot.Size++
	require.EqualValues(t, 456, a.Summary.Size)
	require.Error(t, a.CheckCurrent(f.recorded))
}

func successfulAzureUpload(t *testing.T) uploadFixture {
	t.Helper()
	f := successfulUpload(t)
	for _, c := range []*api.OpenBaoCluster{f.prior, f.recorded} {
		target := &c.Spec.Backup.Target
		target.Provider = "azure"
		target.Bucket = "ignored-legacy-bucket"
		target.Azure = &api.AzureTargetConfig{StorageAccount: "emulated", Container: "chosen-container"}
	}
	for _, s := range []*core.PodSpec{&f.job.Spec.Template.Spec, &f.pods[0].Spec} {
		c := &s.Containers[0]
		c.Env[1].Value = "azure"
		c.Env[2].Value = "chosen-container"
		c.Env = append(c.Env, core.EnvVar{Name: "BACKUP_AZURE_STORAGE_ACCOUNT", Value: "emulated"},
			core.EnvVar{Name: "BACKUP_AZURE_CONTAINER", Value: "chosen-container"})
	}
	return f
}

func TestBackupAzureDestination(t *testing.T) {
	f := successfulAzureUpload(t)
	_, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	env := f.pods[0].Spec.Containers[0].Env
	for _, i := range []int{2, 4, 5} {
		saved := env[i].Value
		env[i].Value = "ignored-legacy-bucket"
		_, err = CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
		require.ErrorContains(t, err, env[i].Name)
		env[i].Value = saved
	}
}

func TestGuardedRetention(t *testing.T) {
	f := successfulUpload(t)
	f.recorded.Spec.Backup.Retention = &api.BackupRetention{MaxCount: 1}
	worker := f.job.DeepCopy()
	worker.Name, worker.UID = "retention", "worker"
	worker.Labels = map[string]string{"openbao.org/retention-run": "selected-job"}
	worker.Spec.Template.Labels = map[string]string{"openbao.org/retention-run": "selected-job"}
	worker.Spec.Template.Spec.Containers = []core.Container{{Name: "retention", Env: []core.EnvVar{
		{Name: "EXECUTOR_MODE", Value: "retention-guarded-storage"},
		{Name: "RETENTION_SOURCE_JOB_UID", Value: "selected-job"},
		{Name: "RETENTION_KEY", Value: "selected"},
		{Name: "RETENTION_MAX_COUNT", Value: "1"},
	}}}
	require.NoError(t, CheckGuardedRetention(f.recorded, f.job, worker))
	for name, change := range map[string]func(*batch.Job){
		"previous worker of same cluster": func(w *batch.Job) { w.Labels["openbao.org/retention-run"] = "prior-source" },
		"other template":                  func(w *batch.Job) { w.Spec.Template.Labels = nil },
		"foreign owner":                   func(w *batch.Job) { w.OwnerReferences[0].UID = "unrelated-cluster-uid" },
		"pending worker":                  func(w *batch.Job) { w.Status.Conditions = nil },
		"wrong frozen count":              func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Env[3].Value = "7" },
		"other upload":                    func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Env[1].Value = "prior-source" },
		"other key":                       func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Env[2].Value = "prior.snap" },
		"wrong mode":                      func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Env[0].Value = "backup" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := worker.DeepCopy()
			change(changed)
			require.Error(t, CheckGuardedRetention(f.recorded, f.job, changed))
		})
	}
}
