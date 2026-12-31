package journey

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

const (
	backupContainer  = "backup"
	restoreContainer = "restore"
)

// Artifact is a value captured at a successful backup. A later write to
// cluster status cannot change the producer or select a different object.
type Artifact struct {
	ClusterUID, JobUID, PodUID types.UID
	Trigger, Key               string
	Summary                    api.BackupSnapshotSummary
	store                      objectStore
}

type objectStore struct {
	provider, endpoint, bucket, account string
}

// Backups belongs to one ordered provider fixture. Key by the execution
// that supplied the result so another attempt cannot inherit its upload.
type Backups struct {
	receipts map[*Execution]Artifact
}

type BackupStep struct {
	*Execution
	history  *Backups
	input    Artifact
	trigger  string
	recovery *Recovery
}

func (b *Backups) Start(run *Execution) (*BackupStep, error) {
	step := &BackupStep{Execution: run, history: b}
	if id := run.contract.source; id != "" {
		prior := run.plan.completed[id]
		a, ok := b.receipts[prior]
		if !ok || string(a.ClusterUID) != run.uid {
			return nil, fmt.Errorf("missing backup from completed case %s on UID %s", id, run.uid)
		}
		step.input = a
	}
	return step, nil
}

func (s *BackupStep) Source() Artifact { return s.input }

// Request binds the token before the first write, including a rejected
// version. A retry of that edit must still request the same backup.
func (s *BackupStep) Request(c *api.OpenBaoCluster, token string) error {
	if err := s.Permit(RequestBackup, string(c.UID)); err != nil {
		return err
	}
	if token == "" || (s.trigger != "" && s.trigger != token) || token == s.input.Trigger {
		s.rejected = fmt.Errorf("missing, changed or reused backup trigger in %s", s.contract.id)
		return s.rejected
	}
	s.trigger = token
	return nil
}

func (s *BackupStep) Uploaded(c *api.OpenBaoCluster, a Artifact) (err error) {
	defer func() {
		if err != nil && s.rejected == nil {
			s.rejected = err
		}
	}()
	if s.trigger == "" || a.Trigger != s.trigger || string(a.ClusterUID) != s.uid {
		return fmt.Errorf("upload does not match the request in %s", s.contract.id)
	}
	if err := a.CheckCurrent(c); err != nil {
		return err
	}
	if s.contract.source != "" {
		if err := a.Follows(s.input); err != nil {
			return err
		}
	}
	if s.history.receipts == nil {
		s.history.receipts = make(map[*Execution]Artifact)
	}
	if _, done := s.history.receipts[s.Execution]; done {
		return fmt.Errorf("duplicate upload in %s", s.contract.id)
	}
	s.history.receipts[s.Execution] = a
	return nil
}

// Check runs in per-spec cleanup. Only Execution.Finalize publishes the
// completed producer to its consumers.
func (s *BackupStep) Check() error {
	if s == nil {
		return fmt.Errorf("backup step never started")
	}
	if s.attempts[SubmitRestore] != 0 && (s.recovery == nil || !s.recovery.Released() || !s.recovery.population.verified) {
		return fmt.Errorf("unverified restore release for %s", s.contract.id)
	}
	if _, ok := s.history.receipts[s.Execution]; !ok && s.attempts[RequestBackup] != 0 {
		return fmt.Errorf("missing successful upload for %s", s.contract.id)
	}
	return nil
}

// These installations use explicit endpoints and an Azure container that
// differs from the legacy bucket field. Check the actual executor inputs.
func destination(target api.BackupTarget) objectStore {
	store := objectStore{provider: target.Provider, endpoint: target.Endpoint, bucket: target.Bucket}
	if target.Provider == "azure" && target.Azure != nil {
		store.account, store.bucket = target.Azure.StorageAccount, target.Azure.Container
	}
	return store
}

func (a Artifact) checkExecutor(job *batch.Job, pod *core.Pod, container string) error {
	if !executorOwnedBy(pod, job) {
		return fmt.Errorf("executor Pod %s does not belong to Job %s", pod.Name, job.Name)
	}
	want := map[string]string{"BACKUP_PROVIDER": a.store.provider, "BACKUP_BUCKET": a.store.bucket, "BACKUP_ENDPOINT": a.store.endpoint}
	if a.store.provider == "azure" {
		want["BACKUP_AZURE_STORAGE_ACCOUNT"] = a.store.account
		want["BACKUP_AZURE_CONTAINER"] = a.store.bucket
	}
	if container == backupContainer {
		want["BACKUP_KEY"] = a.Key
	} else {
		owner := metav1.GetControllerOfNoCopy(job)
		if owner == nil {
			return fmt.Errorf("restore Job %s has no controller", job.Name)
		}
		want["RESTORE_REQUEST_NAME"] = owner.Name
		want["RESTORE_REQUEST_UID"] = string(owner.UID)
		want["RESTORE_KEY"] = a.Key
		want["RESTORE_BUCKET"] = a.store.bucket
		want["RESTORE_ENDPOINT"] = a.store.endpoint
	}
	if err := checkStorageEnv(&job.Spec.Template.Spec, container, want); err != nil {
		return fmt.Errorf("executor Job %s: %w", job.Name, err)
	}
	if err := checkStorageEnv(&pod.Spec, container, want); err != nil {
		return fmt.Errorf("executor Pod %s: %w", pod.Name, err)
	}
	return nil
}

// CheckGuardedRetention ties the completed storage worker to the specific upload.
// The deletion count in cluster status is a report, not a bucket inventory.
func CheckGuardedRetention(c *api.OpenBaoCluster, source, worker *batch.Job) error {
	if err := CheckJobOwner(worker, c); err != nil {
		return err
	}
	state, err := SnapshotJobState(worker.Status)
	if err != nil || state != SnapshotSucceeded || worker.Status.Succeeded != 1 || worker.UID == "" || worker.DeletionTimestamp != nil ||
		len(worker.Spec.Template.Spec.Containers) != 1 || source.UID == "" || worker.UID == source.UID || c.Spec.Backup == nil || c.Spec.Backup.Retention == nil {
		return fmt.Errorf("expected a separate completed retention worker for %s", source.Name)
	}
	run := string(source.UID)
	if worker.Labels["openbao.org/retention-run"] != run || worker.Spec.Template.Labels["openbao.org/retention-run"] != run {
		return fmt.Errorf("retention worker %s belongs to a different upload", worker.Name)
	}
	return checkStorageEnv(&worker.Spec.Template.Spec, "retention", map[string]string{
		"EXECUTOR_MODE":            "retention-guarded-storage",
		"RETENTION_SOURCE_JOB_UID": run,
		"RETENTION_KEY":            source.Annotations["openbao.org/backup-key"],
		"RETENTION_MAX_COUNT":      fmt.Sprint(c.Spec.Backup.Retention.MaxCount),
	})
}

// A projected or duplicate value cannot prove which object the executor used.
func checkStorageEnv(spec *core.PodSpec, container string, want map[string]string) error {
	var executor *core.Container
	for i := range spec.Containers {
		if spec.Containers[i].Name == container {
			if executor != nil {
				return fmt.Errorf("multiple %s containers", container)
			}
			executor = &spec.Containers[i]
		}
	}
	if executor == nil {
		return fmt.Errorf("no %s container", container)
	}
	seen := make(map[string]bool, len(want))
	for _, v := range executor.Env {
		expected, needed := want[v.Name]
		if !needed {
			continue
		}
		if seen[v.Name] || v.ValueFrom != nil || v.Value != expected || expected == "" {
			return fmt.Errorf("unexpected or repeated %s on %s", v.Name, container)
		}
		seen[v.Name] = true
	}
	for name := range want {
		if !seen[name] {
			return fmt.Errorf("missing %s on %s", name, container)
		}
	}
	return nil
}

// Follows checks two successful receipts from a single source. A later
// snapshot may contain the same bytes, but cannot reuse a Job, Pod or key.
func (a Artifact) Follows(first Artifact) error {
	if a.ClusterUID == "" || a.ClusterUID != first.ClusterUID || first.store != a.store ||
		a.JobUID == "" || first.JobUID == "" || a.JobUID == first.JobUID ||
		a.PodUID == "" || first.PodUID == "" || a.PodUID == first.PodUID ||
		a.Key == "" || first.Key == "" || a.Key == first.Key ||
		(first.Trigger == "") != (a.Trigger == "") || (first.Trigger != "" && a.Trigger == first.Trigger) {
		return fmt.Errorf("expected a separate backup of cluster UID %q after Job UID %q", first.ClusterUID, first.JobUID)
	}
	return nil
}

// CheckBackupAttempt ties the accepted trigger to this Job, including a
// failed attempt that has no snapshot. Stored timestamps use whole seconds.
func CheckBackupAttempt(c *api.OpenBaoCluster, job *batch.Job, trigger string) error {
	if err := CheckJobOwner(job, c); err != nil {
		return err
	}
	var receipt struct {
		Time, ScheduledTime time.Time
		ManualTrigger       string
	}
	if err := json.Unmarshal([]byte(job.Annotations["kubebao.org/backup-attempt"]), &receipt); err != nil {
		return fmt.Errorf("invalid attempt on backup Job %s: %w", job.Name, err)
	}
	status := c.Status.Backup
	if job.UID == "" || receipt.Time.IsZero() || receipt.ScheduledTime.IsZero() ||
		receipt.ManualTrigger != trigger || status == nil || status.LastHandledManualTrigger != trigger ||
		status.LastAttemptTime == nil || !status.LastAttemptTime.Time.Equal(receipt.Time.Truncate(time.Second)) ||
		status.LastAttemptScheduledTime == nil || !status.LastAttemptScheduledTime.Time.Equal(receipt.ScheduledTime.Truncate(time.Second)) {
		return fmt.Errorf("backup Job %s does not identify the recorded attempt", job.Name)
	}
	return nil
}

var objectDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func CaptureBackup(before, live *api.OpenBaoCluster, job *batch.Job, pods []core.Pod, trigger string) (Artifact, error) {
	if err := CheckBackupAttempt(live, job, trigger); err != nil {
		return Artifact{}, err
	}
	state, err := SnapshotJobState(job.Status)
	if err != nil || state != SnapshotSucceeded || job.Status.Succeeded != 1 || before == nil || live.UID != before.UID || before.Spec.Backup == nil {
		return Artifact{}, fmt.Errorf("expected a single successful backup Job on the original source")
	}
	a := Artifact{ClusterUID: live.UID, JobUID: job.UID, Trigger: trigger, Key: job.Annotations["openbao.org/backup-key"], store: destination(before.Spec.Backup.Target)}
	var count int64
	if prior := before.Status.Backup; prior != nil {
		count = prior.SuccessfulBackups
		if prior.LastBackupName == a.Key {
			return Artifact{}, fmt.Errorf("backup Job %s reused the previous key", job.Name)
		}
	}
	if live.Status.Backup.SuccessfulBackups != count+1 {
		return Artifact{}, fmt.Errorf("expected one new successful backup for Job %s", job.Name)
	}
	if err := a.observeUpload(job, pods); err != nil {
		return Artifact{}, err
	}
	return a, a.CheckCurrent(live)
}

func (a *Artifact) observeUpload(job *batch.Job, pods []core.Pod) error {
	for i := range pods {
		pod := &pods[i]
		if !metav1.IsControlledBy(pod, job) {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			term := status.State.Terminated
			if status.Name != backupContainer || term == nil || term.ExitCode != 0 {
				continue
			}
			if a.PodUID != "" || pod.Status.Phase != core.PodSucceeded {
				return fmt.Errorf("ambiguous successful executor for Job %s", job.Name)
			}
			if err := a.checkExecutor(job, pod, backupContainer); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(term.Message), &a.Summary); err != nil {
				return fmt.Errorf("invalid backup summary for Job %s: %w", job.Name, err)
			}
			a.PodUID = pod.UID
		}
	}
	return nil
}

func (a Artifact) complete() bool {
	return a.ClusterUID != "" && a.JobUID != "" && a.PodUID != "" && a.Key != "" && objectDigest.MatchString(a.Summary.Digest) &&
		a.Summary.Size > 0 && a.Summary.ClusterID != "" && a.Summary.Version != ""
}

func (a Artifact) CheckCurrent(live *api.OpenBaoCluster) error {
	if live == nil || !a.complete() {
		return fmt.Errorf("missing source, executor or snapshot evidence")
	}
	b := live.Status.Backup
	if live.UID != a.ClusterUID || live.DeletionTimestamp != nil || live.Spec.Backup == nil || destination(live.Spec.Backup.Target) != a.store ||
		b == nil || b.LastBackupName != a.Key || b.LastHandledManualTrigger != a.Trigger || b.LastBackupSize != a.Summary.Size ||
		b.LatestSnapshot == nil || *b.LatestSnapshot != a.Summary {
		return fmt.Errorf("source does not record the artifact produced by Job UID %s", a.JobUID)
	}
	return nil
}
