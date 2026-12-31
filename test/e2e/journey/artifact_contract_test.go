package journey

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/stretchr/testify/require"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	scheduledSecret  = "scheduled"
	backupPathStyle  = "BACKUP_USE_PATH_STYLE"
	fixturePathStyle = "true"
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
	before.Spec.Backup.Target.CredentialsSecretRef = &core.LocalObjectReference{Name: "injected"}
	before.Status.Backup = &api.BackupStatus{SuccessfulBackups: 1, LastBackupName: "earlier"}
	current := before.DeepCopy()
	summary := api.BackupSnapshotSummary{Digest: "sha256:" + strings.Repeat("b", 64), Size: 456, Version: "2.7.4", ClusterID: "native-id"}
	current.Status.Backup = &api.BackupStatus{SuccessfulBackups: 2, LastBackupName: "selected", LastBackupSize: 456,
		LastBackupTime: at.DeepCopy(), LastAttemptTime: &at, LastAttemptScheduledTime: &metav1.Time{Time: at.Add(-time.Minute)}, LastHandledManualTrigger: "requested", LatestSnapshot: &summary}
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "backup", Namespace: "tenant", UID: "selected-job",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(current, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations: map[string]string{"openbao.org/owner-uid": "source-id", "openbao.org/backup-key": "selected",
			"kubebao.org/backup-attempt": `{"manualTrigger":"requested","time":"2026-01-01T01:02:03.123Z","scheduledTime":"2026-01-01T01:01:03.710Z"}`}},
		Status: batch.JobStatus{Succeeded: 1, Conditions: []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}}}
	job.Spec.Template.Spec.Containers = []core.Container{{Name: "backup", Env: []core.EnvVar{
		{Name: "BACKUP_KEY", Value: "selected"}, {Name: "BACKUP_PROVIDER", Value: "s3"}, {Name: "BACKUP_BUCKET", Value: "source-bucket"}, {Name: "BACKUP_ENDPOINT", Value: "http://store"},
		{Name: backupPathStyle, Value: fixturePathStyle},
	}}}
	mountFixtureCredentials(&job.Spec.Template.Spec, "creds", "injected")
	pod := backupWorker(job, "executor")
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Status.Phase = core.PodSucceeded
	end := pod.Status.ContainerStatuses[0].State.Terminated
	data, err := json.Marshal(summary)
	require.NoError(t, err)
	end.ExitCode, end.Message = 0, string(data)
	return uploadFixture{prior: before, recorded: current, job: job, pods: []core.Pod{pod}}
}

func mountFixtureCredentials(spec *core.PodSpec, volume, secret string) {
	spec.Containers[0].VolumeMounts = []core.VolumeMount{{Name: volume, ReadOnly: true, MountPath: "/etc/bao/backup/credentials"}}
	spec.Volumes = []core.Volume{{Name: volume, VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: secret}}}}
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

func TestS3Selection(t *testing.T) {
	// Bits follow declaration order. The schedule runs on another installation.
	valid := map[int]bool{0: true, 1: true, 3: true, 5: true, 7: true, 15: true}
	for mask := range 32 {
		t.Run(fmt.Sprintf("%05b", mask), func(t *testing.T) {
			var ids []string
			for i, id := range []string{S3Initial, S3Restore, S3Recovered, S3Interrupted, ScheduledS3} {
				if mask&(1<<i) != 0 {
					ids = append(ids, id)
				}
			}
			p, err := backupPlan(ids...)
			require.Equal(t, valid[mask&15], err == nil, "%v", err)
			if err != nil {
				return
			}
			if mask&4 != 0 {
				source := S3Initial
				if mask&2 != 0 {
					source = S3Restore
				}
				require.Equal(t, source, p.selected[S3Recovered].source)
			}
			if mask&8 != 0 {
				require.Equal(t, S3Recovered, p.selected[S3Interrupted].source)
			}
		})
	}
	_, err := backupPlan(S3Initial, S3Recovered, S3Restore, S3Interrupted)
	require.Error(t, err)
}

func TestS3SnapshotValues(t *testing.T) {
	for _, tc := range []struct{ id, before, after string }{
		{S3Initial, "bar", "after-first"}, {S3Restore, "after-first", "bar"},
		{S3Recovered, "recovered", "after-retry"}, {S3Interrupted, "after-retry", "recovered"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			step := &BackupStep{Execution: &Execution{contract: contract{id: tc.id}}, BeforeValue: tc.before, AfterValue: tc.after}
			require.NoError(t, step.checkData())
			for _, value := range []string{"", tc.before, "older-snapshot"} {
				step.AfterValue = value
				require.Error(t, step.checkData())
			}
			step.BeforeValue, step.AfterValue = tc.after, tc.after
			require.Error(t, step.checkData(), "ineffective restore or no write after upload")
		})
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
					require.NoError(t, step.Request(f.recorded, "retention-trigger"))
					want.JobUID, want.PodUID, want.Key, want.ManualTrigger = "retained-job", "retained-pod", "retained-key", "retention-trigger"
					f.recorded.Status.Backup.LastBackupName, f.recorded.Status.Backup.LastHandledManualTrigger = want.Key, want.ManualTrigger
				} else {
					require.NoError(t, step.Request(f.prior, want.ManualTrigger))
				}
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
			require.Error(t, step.Submit(f.recorded, request), "missing original population")
			sets, pods := restoreInventory(f.recorded, 1)
			_, err = step.ObserveOriginal(f.recorded, sets, pods)
			require.NoError(t, err)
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
				receipt.ManualTrigger = "other-attempt"
				current.Status.Backup.LastHandledManualTrigger = receipt.ManualTrigger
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

func TestS3RetryPreservesAllUploads(t *testing.T) {
	f := successfulUpload(t)
	first, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	postResume := first
	postResume.JobUID, postResume.PodUID, postResume.Key, postResume.ManualTrigger = "post-job", "post-pod", "after-resume", "post-trigger"
	postResume.successes++
	for _, tc := range []struct {
		name    string
		restore bool
		key     string
		accept  bool
	}{
		{"reused first key after Resume", true, first.Key, false},
		{"new third key", true, "recovery-key", true},
		{"reused failed key", true, "failed-key", false},
		{"restore filtered out", false, "recovery-key", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Seed only the completed producer receipts. Each row has a fresh
			// trigger, Job, executor and matching success count, even on key reuse.
			receipts := map[*Execution]Artifact{{contract: contract{id: S3Initial}}: first}
			previous := first
			if tc.restore {
				receipts[&Execution{contract: contract{id: S3Restore}}] = postResume
				previous = postResume
			}
			next := previous
			next.JobUID, next.PodUID, next.Key, next.ManualTrigger = "retry-job", "retry-pod", tc.key, "retry-trigger"
			next.successes++
			live := f.recorded.DeepCopy()
			b := live.Status.Backup
			b.SuccessfulBackups, b.LastBackupName, b.LastHandledManualTrigger = next.successes, next.Key, next.ManualTrigger
			step := BackupStep{Execution: &Execution{uid: "source-id", contract: contract{id: S3Recovered, source: S3Initial}}, input: previous, history: &Backups{receipts: receipts},
				trigger: next.ManualTrigger, failure: failedAttempt{key: "failed-key"}, BeforeValue: "recovered", AfterValue: "after-retry"}
			if tc.restore {
				step.contract.source = S3Restore
			}
			require.NoError(t, step.checkData())
			require.NoError(t, next.CheckCurrent(live))
			require.NoError(t, next.Follows(previous))
			err := step.Uploaded(live, next)
			require.Equal(t, tc.accept, err == nil, "%v", err)
		})
	}
}

func TestDistinctBackups(t *testing.T) {
	f := successfulUpload(t)
	first, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	next := first
	next.JobUID, next.PodUID, next.Key, next.ManualTrigger = "second-job", "second-pod", "new-key", "second-trigger"
	require.NoError(t, next.Follows(first))
	for name, change := range map[string]func(*Artifact){
		"source":                      func(a *Artifact) { a.ClusterUID = "different" },
		"destination":                 func(a *Artifact) { a.store.bucket = "other-bucket" },
		"job":                         func(a *Artifact) { a.JobUID = first.JobUID },
		"pod":                         func(a *Artifact) { a.PodUID = first.PodUID },
		"key":                         func(a *Artifact) { a.Key = first.Key },
		"trigger":                     func(a *Artifact) { a.ManualTrigger = first.ManualTrigger },
		"scheduled instead of manual": func(a *Artifact) { a.ManualTrigger = "" },
	} {
		t.Run(name, func(t *testing.T) { copy := next; change(&copy); require.Error(t, copy.Follows(first)) })
	}
	first.ManualTrigger, next.ManualTrigger = "", ""
	require.NoError(t, next.Follows(first))
	require.Error(t, Artifact{}.Follows(first))
	require.Error(t, next.Follows(Artifact{}))
}

func TestBackupProducer(t *testing.T) {
	f := successfulUpload(t)
	observed, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	require.Equal(t, "selected", observed.Key)
	require.Equal(t, f.pods[0].UID, observed.PodUID)
	// Keep the full Job times even though status records whole seconds.
	require.Equal(t, time.Date(2026, 1, 1, 1, 2, 3, 123_000_000, time.UTC), observed.Time)
	require.Equal(t, time.Date(2026, 1, 1, 1, 1, 3, 710_000_000, time.UTC), observed.ScheduledTime)

	t.Run("Job and status agree on a different request", func(t *testing.T) {
		_, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "other")
		require.Error(t, err)
	})

	for name, change := range map[string]func(uploadFixture){
		"prior UID":                 func(f uploadFixture) { f.prior.UID = "old-source" },
		"stale key despite trigger": func(f uploadFixture) { f.prior.Status.Backup.LastBackupName = "selected" },
		"same count":                func(f uploadFixture) { f.recorded.Status.Backup.SuccessfulBackups-- },
		"stale failure time": func(f uploadFixture) {
			f.recorded.Status.Backup.LastFailureTime = f.recorded.Status.Backup.LastAttemptTime
		},
		"stale failure count": func(f uploadFixture) { f.recorded.Status.Backup.ConsecutiveFailures++ },
		"stale reason":        func(f uploadFixture) { f.recorded.Status.Backup.LastFailureReason = "Failed" },
		"stale message":       func(f uploadFixture) { f.recorded.Status.Backup.LastFailureMessage = "old" },
		"two successes":       func(f uploadFixture) { f.recorded.Status.Backup.SuccessfulBackups++ },
		"receipt from another request": func(f uploadFixture) {
			a := f.job.Annotations
			a["kubebao.org/backup-attempt"] = strings.Replace(a["kubebao.org/backup-attempt"], "requested", "other", 1)
		},
		"missing status": func(f uploadFixture) { f.recorded.Status.Backup = nil },
		"attempt subsecond drift": func(f uploadFixture) {
			b := f.recorded.Status.Backup
			b.LastAttemptTime.Time = b.LastAttemptTime.Add(time.Nanosecond)
		},
		"scheduled subsecond drift": func(f uploadFixture) {
			b := f.recorded.Status.Backup
			b.LastAttemptScheduledTime.Time = b.LastAttemptScheduledTime.Add(time.Nanosecond)
		},
		"scheduled time": func(f uploadFixture) { f.recorded.Status.Backup.LastAttemptScheduledTime = nil },
		"different attempt": func(f uploadFixture) {
			f.recorded.Status.Backup.LastAttemptTime.Time = f.recorded.Status.Backup.LastAttemptTime.Add(time.Second)
		},
		"no terminal condition":      func(f uploadFixture) { f.job.Status.Conditions = nil },
		"annotation only":            func(f uploadFixture) { f.job.Annotations["openbao.org/backup-key"] = "another-key" },
		"template key":               func(f uploadFixture) { f.job.Spec.Template.Spec.Containers[0].Env[0].Value = "other-object" },
		"Pod key":                    func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[0].Value = "other-object" },
		"other Job credentials":      func(f uploadFixture) { f.job.Spec.Template.Spec.Volumes[0].Secret.SecretName = scheduledSecret },
		"other Pod credentials":      func(f uploadFixture) { f.pods[0].Spec.Volumes[0].Secret.SecretName = scheduledSecret },
		"source credentials changed": func(f uploadFixture) { f.recorded.Spec.Backup.Target.CredentialsSecretRef.Name = scheduledSecret },
		"foreign bucket":             func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[2].Value = "different-bucket" },
		"projected key":              func(f uploadFixture) { f.pods[0].Spec.Containers[0].Env[0].ValueFrom = &core.EnvVarSource{} },
		"missing key":                func(f uploadFixture) { c := &f.pods[0].Spec.Containers[0]; c.Env = c.Env[1:] },
		"duplicate key":              func(f uploadFixture) { c := &f.pods[0].Spec.Containers[0]; c.Env = append(c.Env, c.Env[0]) },
		"wrong executor":             func(f uploadFixture) { f.pods[0].Spec.Containers[0].Name = "sidecar" },
		"foreign Pod":                func(f uploadFixture) { f.pods[0].OwnerReferences[0].Name = "different-job" },
		"unknown executor":           func(f uploadFixture) { f.pods[0].UID = "" },
		"prior failed worker":        func(f uploadFixture) { f.job.Status.Failed++ },
		"uncounted worker": func(f uploadFixture) {
			f.job.Status.UncountedTerminatedPods = &batch.UncountedTerminatedPods{Succeeded: []types.UID{"pending-worker"}}
		},
		"unstarted executor": func(f uploadFixture) {
			f.pods[0].Status.ContainerStatuses[0].State.Terminated.StartedAt = metav1.Time{}
		},
		"missing worker label": func(f uploadFixture) { delete(f.pods[0].Labels, batch.JobNameLabel) },
		"other Job label":      func(f uploadFixture) { f.pods[0].Labels[batch.ControllerUidLabel] = "other-job" },
		"failed executor":      func(f uploadFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 },
		"missing result":       func(f uploadFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated.Message = "{}" },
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
			change(f)
			_, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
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
	pods[1].Status.Phase = core.PodFailed
	pods[1].Status.ContainerStatuses[0].State.Terminated.ExitCode = 5
	pods[1].Labels = nil
	_, err = CaptureBackup(f.prior, f.recorded, f.job, pods, "requested")
	require.Error(t, err, "an extra failed attempt with no labels")
	pods[1].OwnerReferences[0].UID = "unrelated-owner"
	pods[1].Labels = f.pods[0].Labels
	a, err := CaptureBackup(f.prior, f.recorded, f.job, pods, "requested")
	require.NoError(t, err)
	f.recorded.Status.Backup.LatestSnapshot.Size++
	require.EqualValues(t, 456, a.Summary.Size)
	require.Error(t, a.CheckCurrent(f.recorded))
}

// Azure and GCS executors omit the RustFS addressing options.
func cloudFixtureEnv(c *core.Container, provider, bucket string) {
	c.Env = slices.DeleteFunc(c.Env, func(v core.EnvVar) bool {
		return v.Name == backupPathStyle || v.Name == "RESTORE_USE_PATH_STYLE"
	})
	for i, v := range c.Env {
		switch v.Name {
		case "BACKUP_PROVIDER":
			c.Env[i].Value = provider
		case "BACKUP_BUCKET", "RESTORE_BUCKET":
			c.Env[i].Value = bucket
		}
	}
}

func azureFixtureEnv(c *core.Container, account, container string) {
	cloudFixtureEnv(c, "azure", container)
	c.Env = append(c.Env, core.EnvVar{Name: "BACKUP_AZURE_STORAGE_ACCOUNT", Value: account},
		core.EnvVar{Name: "BACKUP_AZURE_CONTAINER", Value: container})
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
		azureFixtureEnv(&s.Containers[0], "emulated", "chosen-container")
	}
	return f
}

func backupWorker(job *batch.Job, name string) core.Pod {
	pod := executorPod(job.Name, types.UID(name), job.UID)
	pod.Name = name
	pod.Labels = map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID), "batch.kubernetes.io/job-name": job.Name}
	return pod
}

func failedBackupPod(job *batch.Job) core.Pod {
	pod := backupWorker(job, "failed-pod")
	pod.Spec = *job.Spec.Template.Spec.DeepCopy()
	pod.Status.ContainerStatuses[0].State.Terminated.ExitCode = 5
	return pod
}

func TestS3CredentialDirectory(t *testing.T) {
	const override = "BACKUP_CREDENTIALS_PATH"
	for name, change := range map[string]func(*core.Container){
		"path": func(c *core.Container) {
			c.Env = append(c.Env, core.EnvVar{Name: override, Value: "/scheduled"})
		},
		"indirect path": func(c *core.Container) {
			c.Env = append(c.Env, core.EnvVar{Name: override, ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{FieldPath: "metadata.name"}}})
		},
		"indirect environment": func(c *core.Container) {
			c.EnvFrom = []core.EnvFromSource{{ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "options"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := successfulUpload(t)
			for _, spec := range []*core.PodSpec{&f.job.Spec.Template.Spec, &f.pods[0].Spec} {
				saved := spec.DeepCopy()
				executor := &spec.Containers[0]
				executor.VolumeMounts = append(executor.VolumeMounts, core.VolumeMount{Name: scheduledSecret, MountPath: "/scheduled", ReadOnly: true})
				spec.Volumes = append(spec.Volumes, core.Volume{Name: scheduledSecret, VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: scheduledSecret}}})
				_, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
				require.NoError(t, err, "a second mount does not select it")
				change(executor)
				_, err = CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
				require.Error(t, err)
				*spec = *saved
			}
		})
	}
}

func TestS3FailedExecutor(t *testing.T) {
	job := successfulUpload(t).job
	pod := failedBackupPod(job)
	store := objectStore{provider: "s3", bucket: "source-bucket", endpoint: "http://store", s3Secret: "injected"}
	require.Error(t, store.checkStorageFailure(job, nil), "deadline without an executor")
	require.NoError(t, store.checkStorageFailure(job, []core.Pod{pod}))
	foreign := pod.DeepCopy()
	foreign.OwnerReferences[0].UID = "other-job"
	require.NoError(t, store.checkStorageFailure(job, []core.Pod{*foreign, pod}))
	second := pod.DeepCopy()
	second.UID = "another-worker"
	second.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
	require.Error(t, store.checkStorageFailure(job, []core.Pod{*second, pod}))
	for name, change := range map[string]func(*core.Pod){
		"foreign owner":         func(p *core.Pod) { p.OwnerReferences[0].UID = "another-job" },
		"other Secret":          func(p *core.Pod) { p.Spec.Volumes[0].Secret.SecretName = "different-secret" },
		"unmounted":             func(p *core.Pod) { p.Spec.Containers[0].VolumeMounts[0].Name = "unrelated-volume" },
		"wrong path":            func(p *core.Pod) { p.Spec.Containers[0].VolumeMounts[0].MountPath = "/elsewhere" },
		"configuration failure": func(p *core.Pod) { p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 },
		"JWT failure":           func(p *core.Pod) { p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 2 },
		"wrong bucket":          func(p *core.Pod) { p.Spec.Containers[0].Env[2].Value = "another-bucket" },
		"optional volume":       func(p *core.Pod) { optional := true; p.Spec.Volumes[0].Secret.Optional = &optional },
		"partial volume": func(p *core.Pod) {
			p.Spec.Volumes[0].Secret.Items = []core.KeyToPath{{Key: "accessKeyId", Path: "accessKeyId"}}
		},
		"shadowed key": func(p *core.Pod) {
			c := &p.Spec.Containers[0]
			c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: "other", MountPath: "/etc/bao/backup/credentials/secretAccessKey"})
		},
		"never started":       func(p *core.Pod) { p.Status.ContainerStatuses[0].State.Terminated.StartedAt = metav1.Time{} },
		"other process":       func(p *core.Pod) { p.Status.ContainerStatuses[0].Name = "sidecar" },
		"successful executor": func(p *core.Pod) { p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			other := pod.DeepCopy()
			other.UID = "another-pod"
			change(other)
			require.Error(t, store.checkStorageFailure(job, []core.Pod{*other}))
		})
	}
}

func failedUpload(t *testing.T) (uploadFixture, *BackupStep) {
	t.Helper()
	f := successfulUpload(t)
	original, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
	require.NoError(t, err)
	p, err := backupPlan(S3Initial, S3Recovered)
	require.NoError(t, err)
	run, err := p.BeginCase(S3Initial, "source-id")
	require.NoError(t, err)
	var history Backups
	first, err := history.Start(run)
	require.NoError(t, err)
	require.NoError(t, first.Permit(WriteOriginal, run.uid))
	first.BeforeValue = "bar"
	require.NoError(t, first.Request(f.prior, "requested"))
	require.NoError(t, first.Uploaded(f.recorded, original))
	require.NoError(t, first.Permit(WriteDifferent, run.uid))
	first.AfterValue = "after-first"
	require.NoError(t, run.Finalize(first.Check))
	run, err = p.BeginCase(S3Recovered, "source-id")
	require.NoError(t, err)
	step, err := history.Start(run)
	require.NoError(t, err)
	require.NoError(t, step.FailRequest(f.recorded, "unsuccessful"))
	require.NoError(t, step.ObserveFailure(f.recorded))
	f.prior = f.recorded.DeepCopy()
	failed := f.job
	failed.UID = "failed-job"
	failed.Annotations["openbao.org/backup-key"] = "missing.snap"
	failed.Spec.Template.Spec.Containers[0].Env[0].Value = "missing.snap"
	failed.Annotations["kubebao.org/backup-attempt"] = `{"manualTrigger":"unsuccessful","time":"2026-01-01T01:03:03Z","scheduledTime":"2026-01-01T01:03:03Z"}`
	failed.Status = batch.JobStatus{Failed: 1, Conditions: []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue}}}
	b := f.recorded.Status.Backup
	at := metav1.NewTime(b.LastAttemptTime.Add(time.Minute))
	b.LastAttemptTime, b.LastAttemptScheduledTime, b.LastFailureTime = &at, at.DeepCopy(), at.DeepCopy()
	b.LastHandledManualTrigger = "unsuccessful"
	b.LastFailureReason, b.LastFailureMessage, b.ConsecutiveFailures = "BackupFailed", "Storage failed", 1

	f.pods = []core.Pod{failedBackupPod(failed)}
	require.NoError(t, step.SelectFailedJob(f.prior, failed))
	return f, step
}

func TestS3RetryHistory(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Minute} {
		t.Run(delay.String(), func(t *testing.T) {
			f, step := failedUpload(t)
			ready, err := step.FailureReady(f.recorded, f.job, f.pods)
			require.NoError(t, err)
			require.True(t, ready)
			require.NoError(t, step.Request(f.recorded, "retry"))
			step.BeforeValue, step.AfterValue = "recovered", "after-retry"
			// Acknowledgement and publication can share the previous attempt's second.
			accepted := f.recorded.DeepCopy()
			accepted.Status.Backup.LastHandledManualTrigger = "retry"
			at := metav1.NewTime(accepted.Status.Backup.LastAttemptTime.Add(delay))
			accepted.Status.Backup.LastAttemptTime, accepted.Status.Backup.LastAttemptScheduledTime = &at, at.DeepCopy()
			published := accepted.DeepCopy()
			b := published.Status.Backup
			b.ConsecutiveFailures, b.LastFailureReason, b.LastFailureMessage, b.LastFailureTime = 0, "", "", nil
			b.LastBackupName = "retry.snap"
			b.SuccessfulBackups++
			b.LastBackupTime = b.LastAttemptTime.DeepCopy()
			next := step.input
			next.JobUID, next.PodUID, next.ManualTrigger, next.Key = "retry-job", "retry-pod", "retry", "retry.snap"
			next.successes++
			next.Time, next.ScheduledTime, next.completed = b.LastAttemptTime.Time, b.LastAttemptScheduledTime.Time, b.LastBackupTime.Time
			require.NoError(t, step.Uploaded(published, next))
			require.ErrorContains(t, step.Check(), "publication")
			require.NoError(t, step.ObserveRetry(f.recorded))
			for name, change := range map[string]func(*api.BackupStatus){
				"empty summary":      func(b *api.BackupStatus) { b.LatestSnapshot = nil },
				"other object":       func(b *api.BackupStatus) { b.LastBackupName = "unrelated.snap" },
				"lost failure":       func(b *api.BackupStatus) { b.ConsecutiveFailures = 0 },
				"failure time":       func(b *api.BackupStatus) { b.LastFailureTime = b.LastBackupTime },
				"failure reason":     func(b *api.BackupStatus) { b.LastFailureReason = "AnotherFailure" },
				"failure diagnostic": func(b *api.BackupStatus) { b.LastFailureMessage = "changed" },
				"other attempt":      func(b *api.BackupStatus) { b.LastAttemptTime = b.LastBackupTime },
				"another trigger":    func(b *api.BackupStatus) { b.LastHandledManualTrigger = "outsider" },
			} {
				t.Run(name, func(t *testing.T) {
					trace := *step
					damaged := accepted.DeepCopy()
					change(damaged.Status.Backup)
					require.Error(t, trace.ObserveRetry(damaged))
				})
			}
			require.NoError(t, step.ObserveRetry(accepted))
			regression := *step
			require.Error(t, regression.ObserveRetry(f.recorded), "acknowledgement regressed")
			require.NoError(t, step.ObserveRetry(published))
			regression = *step
			require.Error(t, regression.ObserveRetry(accepted), "success regressed")
			require.NoError(t, step.ObserveRetry(published.DeepCopy()))
			require.NoError(t, step.Check())
		})
	}
}

func TestS3FailureBeforeFirstRead(t *testing.T) {
	t.Run("acknowledged without a worker", func(t *testing.T) {
		f, step := failedUpload(t)
		require.NoError(t, step.ObserveFailure(f.prior))
		accepted := f.prior.DeepCopy()
		a, b := accepted.Status.Backup, f.recorded.Status.Backup
		a.LastHandledManualTrigger = b.LastHandledManualTrigger
		a.LastAttemptTime, a.LastAttemptScheduledTime = b.LastAttemptTime, b.LastAttemptScheduledTime
		require.NoError(t, step.ObserveFailure(accepted))
		regression := *step
		require.Error(t, regression.ObserveFailure(f.prior), "acknowledgement regressed before the failure")
		a.LastAttemptTime = nil
		require.Error(t, step.ObserveFailure(accepted))
		require.Error(t, step.SelectFailedJob(f.prior, f.job))
		require.NoError(t, step.ObserveFailure(f.recorded))
		require.Error(t, step.Request(f.recorded, "retry"))
	})

	for name, change := range map[string]func(*api.BackupStatus){
		"lost attempt":  func(b *api.BackupStatus) { b.LastAttemptTime = nil },
		"lost schedule": func(b *api.BackupStatus) { b.LastAttemptScheduledTime = nil },
		"wrong attempt": func(b *api.BackupStatus) {
			previous := metav1.NewTime(b.LastAttemptTime.Add(-time.Minute))
			b.LastAttemptTime = &previous
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, step := failedUpload(t)
			first := f.recorded.DeepCopy()
			change(first.Status.Backup)
			// A GET after turnover can show the correct timestamps again.
			require.Error(t, step.ObserveFailure(first))
			attempt, err := readAttempt(f.recorded, f.job, "unsuccessful")
			require.NoError(t, err)
			require.NoError(t, attempt.checkRecorded(f.recorded.Status.Backup))
		})
	}
}

func TestS3FailureRequiresPathStyle(t *testing.T) {
	for _, source := range []string{"Job", "Pod"} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/missing=%t", source, missing), func(t *testing.T) {
				f, step := failedUpload(t)
				c := &f.job.Spec.Template.Spec.Containers[0]
				if source == "Pod" {
					c = &f.pods[0].Spec.Containers[0]
				}
				i := slices.IndexFunc(c.Env, func(v core.EnvVar) bool { return v.Name == backupPathStyle })
				require.GreaterOrEqual(t, i, 0)
				if missing {
					c.Env = slices.Delete(c.Env, i, i+1)
				} else {
					c.Env[i].Value = "false"
				}
				ready, err := step.FailureReady(f.recorded, f.job, f.pods)
				require.ErrorContains(t, err, backupPathStyle)
				require.False(t, ready)
			})
		}
	}
}

func TestS3ExpandedKey(t *testing.T) {
	// All persisted strings agree. Only expansion in the container would
	// turn the selected key into an earlier one.
	setKey := func(f uploadFixture, key, prior string) {
		f.job.Annotations["openbao.org/backup-key"] = key
		for _, spec := range []*core.PodSpec{&f.job.Spec.Template.Spec, &f.pods[0].Spec} {
			c := &spec.Containers[0]
			c.Env[0].Value = key
			c.Env = append([]core.EnvVar{{Name: "PRIOR_KEY", Value: prior}}, c.Env...)
		}
	}
	for _, key := range []string{"$(PRIOR_KEY)", "snap$$.name"} {
		t.Run("success/"+key, func(t *testing.T) {
			f := successfulUpload(t)
			setKey(f, key, f.prior.Status.Backup.LastBackupName)
			f.recorded.Status.Backup.LastBackupName = key
			_, err := CaptureBackup(f.prior, f.recorded, f.job, f.pods, "requested")
			require.ErrorContains(t, err, "object key")
		})
		t.Run("failure/"+key, func(t *testing.T) {
			f, step := failedUpload(t)
			setKey(f, key, step.input.Key)
			ready, err := step.FailureReady(f.recorded, f.job, f.pods)
			require.ErrorContains(t, err, "object key")
			require.False(t, ready)
		})
	}
}

func TestS3PaddedKey(t *testing.T) {
	f, step := failedUpload(t)
	key := " " + step.input.Key + " "
	f.job.Annotations["openbao.org/backup-key"] = key
	f.job.Spec.Template.Spec.Containers[0].Env[0].Value = key
	ready, err := step.FailureReady(f.recorded, f.job, []core.Pod{failedBackupPod(f.job)})
	require.Error(t, err)
	require.False(t, ready)
}

func TestS3FailedKey(t *testing.T) {
	f, step := failedUpload(t)
	prior := step.input
	prior.Key, prior.JobUID = "initial-key", "initial-job"
	step.history.receipts[&Execution{}] = prior
	for _, key := range []string{step.input.Key, prior.Key} {
		t.Run(key, func(t *testing.T) {
			j := f.job.DeepCopy()
			j.Annotations["openbao.org/backup-key"] = key
			j.Spec.Template.Spec.Containers[0].Env[0].Value = key
			ready, err := step.FailureReady(f.recorded, j, []core.Pod{failedBackupPod(j)})
			require.ErrorContains(t, err, "reused")
			require.False(t, ready)
		})
	}
}

func TestS3FailurePreservesSuccess(t *testing.T) {
	for name, change := range map[string]func(*api.BackupStatus, *batch.Job){
		"reported once":        nil,
		"uncredited":           func(b *api.BackupStatus, _ *batch.Job) { b.ConsecutiveFailures = 0 },
		"double counted":       func(b *api.BackupStatus, _ *batch.Job) { b.ConsecutiveFailures++ },
		"no diagnostic":        func(b *api.BackupStatus, _ *batch.Job) { b.LastFailureMessage = "" },
		"missing time":         func(b *api.BackupStatus, _ *batch.Job) { b.LastFailureTime = nil },
		"missing reason":       func(b *api.BackupStatus, _ *batch.Job) { b.LastFailureReason = "" },
		"advanced success":     func(b *api.BackupStatus, _ *batch.Job) { b.SuccessfulBackups++ },
		"lost size":            func(b *api.BackupStatus, _ *batch.Job) { b.LastBackupSize = 0 },
		"replaced key":         func(b *api.BackupStatus, j *batch.Job) { b.LastBackupName = j.Annotations["openbao.org/backup-key"] },
		"changed success time": func(b *api.BackupStatus, _ *batch.Job) { b.LastBackupTime = b.LastFailureTime },
		"other bytes":          func(b *api.BackupStatus, _ *batch.Job) { b.LatestSnapshot.Digest = "replaced-bytes" },
		"wrong attempt":        func(b *api.BackupStatus, _ *batch.Job) { b.LastHandledManualTrigger = "unrelated-token" },
		"two failed workers":   func(_ *api.BackupStatus, j *batch.Job) { j.Status.Failed++ },
		"wrong Job endpoint": func(_ *api.BackupStatus, j *batch.Job) {
			j.Spec.Template.Spec.Containers[0].Env[3].Value = "http://other"
		},
		"wrong Job credentials": func(_ *api.BackupStatus, j *batch.Job) {
			j.Spec.Template.Spec.Volumes[0].Secret.SecretName = scheduledSecret
		},
		"different job":   func(_ *api.BackupStatus, j *batch.Job) { j.UID = "selected-job" },
		"failed pod only": func(_ *api.BackupStatus, j *batch.Job) { j.Status.Conditions = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, step := failedUpload(t)
			b, failed, pods := f.recorded.Status.Backup, f.job, f.pods
			if change != nil {
				change(b, failed)
				ready, _ := step.FailureReady(f.recorded, failed, pods)
				require.False(t, ready)
				require.Error(t, step.Request(f.recorded, "another"))
				return
			}
			damaged := f.prior.DeepCopy()
			damaged.Status.Backup.LastBackupName = "discarded"
			require.Error(t, step.ObserveFailure(damaged))
			other := f.recorded.DeepCopy()
			other.Spec.Backup.Target.CredentialsSecretRef.Name = "other-credentials"
			otherPod := pods[0].DeepCopy()
			otherPod.Spec.Volumes[0].Secret.SecretName = "other-credentials"
			_, err := step.FailureReady(other, failed, []core.Pod{*otherPod})
			require.Error(t, err)
			ready, err := step.FailureReady(f.recorded, failed, nil)
			require.Error(t, err)
			require.False(t, ready)
			require.Error(t, step.Request(f.recorded, "retry"))
			ready, err = step.FailureReady(f.recorded, failed, pods)
			require.NoError(t, err)
			require.True(t, ready)
			lost := f.recorded.DeepCopy()
			lost.Status.Backup.ConsecutiveFailures = 0
			require.Error(t, step.ObserveFailure(lost))
			lost.Status.Backup.ConsecutiveFailures = 2
			require.Error(t, step.ObserveFailure(lost))
			require.Error(t, step.Request(f.recorded, "unsuccessful"))
			require.NoError(t, step.Request(f.recorded, "retry"))
			changed := f.recorded.DeepCopy()
			changed.Status.Backup.LastAttemptTime = nil
			require.Error(t, step.ObserveFailure(changed))
			require.Error(t, step.Request(changed, "retry"))
			changed = f.recorded.DeepCopy()
			changed.Status.Backup.LastAttemptScheduledTime = nil
			require.Error(t, step.ObserveFailure(changed))
			b.ConsecutiveFailures++
			require.Error(t, step.Request(f.recorded, "retry"), "failed attempt changed across conflict")
		})
	}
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
	f := successfulAzureUpload(t)
	const mirror = "mirror.example/worker:v2"
	f.job.Spec.Template.Spec.Containers[0].Image = mirror
	f.pods[0].Spec.Containers[0].Image = mirror
	f.recorded.Spec.Backup.Retention = &api.BackupRetention{MaxCount: 1}
	worker := f.job.DeepCopy()
	worker.Name, worker.UID = "retention", "worker"
	worker.Labels = map[string]string{"openbao.org/retention-run": "selected-job"}
	worker.Spec.Template.Labels = map[string]string{"openbao.org/retention-run": "selected-job"}
	worker.Spec.Template.Spec.Containers = []core.Container{{Name: "retention", Image: mirror, Env: []core.EnvVar{
		{Name: "EXECUTOR_MODE", Value: "retention-guarded-storage"},
		{Name: "RETENTION_SOURCE_JOB_UID", Value: "selected-job"},
		{Name: "RETENTION_KEY", Value: "selected"},
		{Name: "RETENTION_MAX_COUNT", Value: "1"},
	}}}
	require.NoError(t, CheckGuardedRetention(f.recorded, f.job, worker))
	t.Run("GCS source", func(t *testing.T) {
		g := successfulUpload(t)
		for _, o := range []*api.OpenBaoCluster{g.prior, g.recorded} {
			o.Spec.Backup.Target.Provider = "gcs"
			o.Spec.Backup.Retention = &api.BackupRetention{MaxCount: 1}
		}
		source := &g.job.Spec.Template.Spec.Containers[0]
		cloudFixtureEnv(source, "gcs", "source-bucket")
		source.Image = mirror
		g.pods[0].Spec = *g.job.Spec.Template.Spec.DeepCopy()
		_, err := CaptureBackup(g.prior, g.recorded, g.job, g.pods, "requested")
		require.NoError(t, err)
		require.NoError(t, CheckGuardedRetention(g.recorded, g.job, worker))
	})
	t.Run("empty refs", func(t *testing.T) {
		source, empty := f.job.DeepCopy(), worker.DeepCopy()
		source.Spec.Template.Spec.Containers[0].Image = ""
		empty.Spec.Template.Spec.Containers[0].Image = ""
		require.Error(t, CheckGuardedRetention(f.recorded, source, empty))
	})
	t.Run("source decoy", func(t *testing.T) {
		source := f.job.DeepCopy()
		spec := &source.Spec.Template.Spec
		spec.Containers[0].Name = "helper"
		require.Error(t, CheckGuardedRetention(f.recorded, source, worker))
		spec.Containers = append(spec.Containers, core.Container{Name: "backup", Image: mirror})
		require.Error(t, CheckGuardedRetention(f.recorded, source, worker))
	})
	for name, change := range map[string]func(*batch.Job){
		"different image": func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Image = "another.example/worker:v2" },
		"retention decoy": func(w *batch.Job) { w.Spec.Template.Spec.Containers[0].Name = "other-process" },
		"additional container": func(w *batch.Job) {
			s := &w.Spec.Template.Spec
			s.Containers = append(s.Containers, core.Container{Name: "another-worker", Image: mirror})
		},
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
