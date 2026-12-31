package journey

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
	ClusterUID, JobUID, PodUID      types.UID
	Trigger, Key                    string
	Summary                         api.BackupSnapshotSummary
	store                           objectStore
	successes                       int64
	completed, attempted, scheduled time.Time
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
	history       *Backups
	input         Artifact
	trigger       string
	failureToken  string
	failureSecret string
	failureSeen   bool
	failedUID     types.UID
	failure       attemptReceipt
	recovery      *Recovery
	// Authenticated reads around an upload or a restore. An action permit
	// cannot substitute for either data observation.
	BeforeValue, AfterValue string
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

// FailRequest freezes the unsuccessful attempt separately from the retry.
func (s *BackupStep) FailRequest(c *api.OpenBaoCluster, token string) error {
	if err := s.Permit(FailBackup, string(c.UID)); err != nil {
		return err
	}
	if err := s.input.CheckCurrent(c); err != nil {
		return err
	}
	if token == "" || token == s.input.Trigger || (s.failureToken != "" && s.failureToken != token) {
		s.rejected = fmt.Errorf("missing, changed or reused failed-backup trigger")
		return s.rejected
	}
	ref := c.Spec.Backup.Target.CredentialsSecretRef
	if ref == nil || ref.Name == "" || (s.failureSecret != "" && s.failureSecret != ref.Name) {
		return fmt.Errorf("missing or changed injected credentials")
	}
	s.failureToken, s.failureSecret = token, ref.Name
	return nil
}

// ObserveFailure follows every status update from before the failing
// trigger until the retry. Never accept a transient second failure or loss
// of the previous snapshot just because a subsequent update repairs it.
func (s *BackupStep) ObserveFailure(c *api.OpenBaoCluster) error {
	if err := s.input.checkSuccess(c); err != nil {
		return err
	}
	ref := c.Spec.Backup.Target.CredentialsSecretRef
	if ref == nil || ref.Name != s.failureSecret {
		return fmt.Errorf("source changed its injected credentials")
	}
	b := c.Status.Backup
	if !s.failureSeen && b.ConsecutiveFailures == 0 {
		return nil
	}
	if b.ConsecutiveFailures != 1 || s.failureToken == "" || b.LastHandledManualTrigger != s.failureToken ||
		b.LastFailureTime.IsZero() || b.LastFailureReason == "" || b.LastFailureMessage == "" {
		return fmt.Errorf("expected exactly one recorded failure on the requested backup")
	}
	s.failureSeen = true
	return nil
}

// FailureReady binds a terminal Job to its reported failure. Either
// observation can still be pending at controller replacement.
func (s *BackupStep) FailureReady(c *api.OpenBaoCluster, job *batch.Job, pods []core.Pod) (bool, error) {
	if err := s.ObserveFailure(c); err != nil {
		return false, err
	}
	receipt, err := readAttempt(c, job, s.failureToken)
	if err != nil {
		return false, err
	}
	state, err := SnapshotJobState(job.Status)
	if err != nil || state == SnapshotSucceeded || job.Status.Succeeded != 0 ||
		job.UID == s.input.JobUID || (s.failedUID != "" && job.UID != s.failedUID) {
		return false, fmt.Errorf("unexpected Job or result for the failed backup %s", job.Name)
	}
	if state != SnapshotFailed || !s.failureSeen {
		return false, nil
	}
	if err := receipt.checkRecorded(c.Status.Backup); err != nil {
		return false, err
	}
	if !failedWithCredentials(job, pods, s.failureSecret) {
		return false, fmt.Errorf("no failed backup executor with the injected credentials for Job %s", job.Name)
	}
	s.failedUID, s.failure = job.UID, receipt
	return true, nil
}

// A deadline can fail a Job without starting any backup executor. Require
// at least one such process to have run with the intended Secret mounted.
// The exit status alone cannot identify the cause of the failure.
func failedWithCredentials(job *batch.Job, pods []core.Pod, secret string) bool {
	for i := range pods {
		p := &pods[i]
		if !executorOwnedBy(p, job) || p.Status.Phase != core.PodFailed {
			continue
		}
		ran := slices.ContainsFunc(p.Status.ContainerStatuses, func(c core.ContainerStatus) bool {
			end := c.State.Terminated
			return c.Name == backupContainer && end != nil && !end.StartedAt.IsZero() && end.ExitCode != 0
		})
		if ran && mountsCredentials(&p.Spec, secret) {
			return true
		}
	}
	return false
}

func mountsCredentials(spec *core.PodSpec, secret string) bool {
	for _, container := range spec.Containers {
		if container.Name != backupContainer {
			continue
		}
		for _, mount := range container.VolumeMounts {
			if mount.MountPath == "/etc/bao/backup/credentials" && mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == "" {
				return slices.ContainsFunc(spec.Volumes, func(v core.Volume) bool {
					return v.Name == mount.Name && v.Secret != nil && secret != "" && v.Secret.SecretName == secret && len(v.Secret.Items) == 0
				})
			}
		}
	}
	return false
}

// Request binds the token before the first write, including a rejected
// version. A retry of that edit must still request the same backup.
func (s *BackupStep) Request(c *api.OpenBaoCluster, token string) error {
	if err := s.Permit(RequestBackup, string(c.UID)); err != nil {
		return err
	}
	if s.contract.id == S3Recovered {
		if s.failedUID == "" || token == s.failureToken {
			return fmt.Errorf("missing failure or reused failed token")
		}
		if err := s.ObserveFailure(c); err != nil {
			return err
		}
		if err := s.failure.checkRecorded(c.Status.Backup); err != nil {
			return err
		}
	} else if s.contract.source != "" {
		if err := s.input.CheckCurrent(c); err != nil {
			return err
		}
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
	if s.trigger == "" || a.Trigger != s.trigger || string(a.ClusterUID) != s.uid || a.JobUID == s.failedUID {
		return fmt.Errorf("upload does not match the request in %s", s.contract.id)
	}
	if err := a.CheckCurrent(c); err != nil {
		return err
	}
	if s.history.receipts == nil {
		s.history.receipts = make(map[*Execution]Artifact)
	}
	if _, done := s.history.receipts[s.Execution]; done {
		return fmt.Errorf("duplicate upload in %s", s.contract.id)
	}
	// A retry must not overwrite the initial snapshot, even if a different
	// backup succeeded between the two uploads.
	for _, prior := range s.history.receipts {
		if err := a.Follows(prior); err != nil {
			return err
		}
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
	if err := s.checkData(); err != nil {
		return err
	}
	if s.attempts[SubmitRestore] != 0 && (s.recovery == nil || !s.recovery.Released() || !s.recovery.population.verified) {
		return fmt.Errorf("unverified restore release for %s", s.contract.id)
	}
	if _, ok := s.history.receipts[s.Execution]; !ok && s.attempts[RequestBackup] != 0 {
		return fmt.Errorf("missing successful upload for %s", s.contract.id)
	}
	return nil
}

// Each S3 restore must undo the exact change made after its source upload.
// The recovery upload carries a third value to distinguish the two snapshots.
func (s *BackupStep) checkData() error {
	var before, after string
	switch s.contract.id {
	case S3Initial:
		before, after = "bar", "after-first"
	case S3Restore:
		before, after = "after-first", "bar"
	case S3Recovered:
		before, after = "recovered", "after-retry"
	case S3Interrupted:
		before, after = "after-retry", "recovered"
	default:
		return nil
	}
	if s.BeforeValue != before || s.AfterValue != after {
		return fmt.Errorf("missing or incorrect KV observations for %s", s.contract.id)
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

type attemptReceipt struct {
	Time, ScheduledTime time.Time
	ManualTrigger       string
}

func readAttempt(c *api.OpenBaoCluster, job *batch.Job, trigger string) (attemptReceipt, error) {
	var receipt attemptReceipt
	if err := CheckJobOwner(job, c); err != nil {
		return receipt, err
	}
	if err := json.Unmarshal([]byte(job.Annotations["kubebao.org/backup-attempt"]), &receipt); err != nil {
		return receipt, fmt.Errorf("invalid attempt on backup Job %s: %w", job.Name, err)
	}
	if job.UID == "" || receipt.Time.IsZero() || receipt.ScheduledTime.IsZero() || receipt.ManualTrigger != trigger {
		return receipt, fmt.Errorf("backup Job %s does not identify this request", job.Name)
	}
	return receipt, nil
}

// CheckBackupAttempt ties the accepted trigger to this Job, including a
// failed attempt that has no snapshot. Stored timestamps use whole seconds.
func CheckBackupAttempt(c *api.OpenBaoCluster, job *batch.Job, trigger string) error {
	receipt, err := readAttempt(c, job, trigger)
	if err != nil {
		return err
	}
	return receipt.checkRecorded(c.Status.Backup)
}

func (r attemptReceipt) checkRecorded(status *api.BackupStatus) error {
	if status == nil || status.LastHandledManualTrigger != r.ManualTrigger ||
		status.LastAttemptTime == nil || !status.LastAttemptTime.Time.Equal(r.Time.Truncate(time.Second)) ||
		status.LastAttemptScheduledTime == nil || !status.LastAttemptScheduledTime.Time.Equal(r.ScheduledTime.Truncate(time.Second)) {
		return fmt.Errorf("backup Job does not identify the recorded attempt")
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
	b := live.Status.Backup
	if b.SuccessfulBackups != count+1 || b.LastBackupTime.IsZero() {
		return Artifact{}, fmt.Errorf("expected one new successful backup for Job %s", job.Name)
	}
	a.successes, a.completed = b.SuccessfulBackups, b.LastBackupTime.Time
	a.attempted, a.scheduled = b.LastAttemptTime.Time, b.LastAttemptScheduledTime.Time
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
	if err := a.checkSuccess(live); err != nil {
		return err
	}
	b := live.Status.Backup
	if b.LastHandledManualTrigger != a.Trigger || b.LastAttemptTime == nil || !b.LastAttemptTime.Time.Equal(a.attempted) ||
		b.LastAttemptScheduledTime == nil || !b.LastAttemptScheduledTime.Time.Equal(a.scheduled) ||
		b.ConsecutiveFailures != 0 || b.LastFailureReason != "" || b.LastFailureMessage != "" || b.LastFailureTime != nil {
		return fmt.Errorf("changed attempt or stale failure on source of Job UID %s", a.JobUID)
	}
	return nil
}

func (a Artifact) checkSuccess(live *api.OpenBaoCluster) error {
	if live == nil || !a.complete() {
		return fmt.Errorf("missing source, executor or snapshot evidence")
	}
	b := live.Status.Backup
	if live.UID != a.ClusterUID || live.DeletionTimestamp != nil || live.Spec.Backup == nil || destination(live.Spec.Backup.Target) != a.store ||
		b == nil || b.LastBackupName != a.Key || b.LastBackupSize != a.Summary.Size ||
		b.LastBackupTime == nil || !b.LastBackupTime.Time.Equal(a.completed) || b.SuccessfulBackups != a.successes ||
		b.LatestSnapshot == nil || *b.LatestSnapshot != a.Summary {
		return fmt.Errorf("source does not record the artifact produced by Job UID %s", a.JobUID)
	}
	return nil
}
