package journey

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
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
	s3Secret                            string
}

// Backups belongs to one ordered provider fixture. Key by the execution
// that supplied the result so another attempt cannot inherit its upload.
type Backups struct {
	receipts map[*Execution]Artifact
}

type failedAttempt struct {
	attemptReceipt
	acknowledged    bool
	job             types.UID
	key             string
	reported        time.Time
	reason, message string
}

type BackupStep struct {
	*Execution
	history                       *Backups
	input                         Artifact
	trigger                       string
	failure                       failedAttempt
	retryAccepted, retryPublished bool
	recovery                      *Recovery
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
	if token == "" || token == s.input.Trigger || (s.failure.ManualTrigger != "" && s.failure.ManualTrigger != token) {
		s.rejected = fmt.Errorf("missing, changed or reused failed-backup trigger")
		return s.rejected
	}
	s.failure.ManualTrigger = token
	return nil
}

// SelectFailedJob pins the expected times before the first history read.
// Only FailureReady can confirm that a worker ran and failed in storage.
func (s *BackupStep) SelectFailedJob(c *api.OpenBaoCluster, job *batch.Job) error {
	if s.failure.ManualTrigger == "" || !s.failure.Time.IsZero() {
		return fmt.Errorf("expected one Job for the failed request")
	}
	attempt, err := readAttempt(c, job, s.failure.ManualTrigger)
	if err != nil {
		return err
	}
	s.failure.attemptReceipt = attempt
	return nil
}

// ObserveFailure follows every status update from before the failing
// trigger until the retry. Never accept a transient second failure or loss
// of the previous snapshot just because a subsequent update repairs it.
func (s *BackupStep) ObserveFailure(c *api.OpenBaoCluster) error {
	if err := s.input.checkSuccess(c); err != nil {
		return err
	}
	b := c.Status.Backup
	pending := s.failure.reported.IsZero() && b.ConsecutiveFailures == 0
	if pending && !s.failure.acknowledged && b.LastHandledManualTrigger == s.input.Trigger {
		return s.input.checkAttempt(b)
	}
	if s.failure.Time.IsZero() {
		return fmt.Errorf("no Job selected for the failed request")
	}
	if err := s.failure.checkRecorded(b); err != nil {
		return err
	}
	s.failure.acknowledged = true
	if pending {
		return nil
	}
	return s.failure.observe(b)
}

func (f *failedAttempt) observe(b *api.BackupStatus) error {
	if b.ConsecutiveFailures != 1 || b.LastFailureTime.IsZero() || b.LastFailureReason == "" || b.LastFailureMessage == "" {
		return fmt.Errorf("expected exactly one recorded failure on the requested backup")
	}
	if f.reported.IsZero() {
		f.reported, f.reason, f.message = b.LastFailureTime.Time, b.LastFailureReason, b.LastFailureMessage
	} else if !f.reported.Equal(b.LastFailureTime.Time) || f.reason != b.LastFailureReason || f.message != b.LastFailureMessage {
		return fmt.Errorf("recorded failure changed before the retry succeeded")
	}
	return nil
}

// ObserveRetry drains the same watch through the live read used by Uploaded.
// The isolated manual retry can be acknowledged before its result appears.
// Until publication both the previous snapshot and its later failure remain.
func (s *BackupStep) ObserveRetry(c *api.OpenBaoCluster) error {
	next, ok := s.history.receipts[s.Execution]
	if !ok || s.failure.job == "" {
		return fmt.Errorf("missing failed or successful attempt")
	}
	b := c.Status.Backup
	if s.retryPublished || (b != nil && b.LastBackupName == next.Key) {
		if err := next.CheckCurrent(c); err != nil {
			return err
		}
		s.retryPublished = true
		return nil
	}
	if err := s.input.checkSuccess(c); err != nil {
		return err
	}
	if err := s.failure.observe(b); err != nil {
		return err
	}
	if !s.retryAccepted && b.LastHandledManualTrigger != next.Trigger {
		return s.failure.checkRecorded(b)
	}
	s.retryAccepted = true
	return next.checkAttempt(b)
}

// FailureReady binds a terminal Job to its reported failure. Either
// observation can still be pending at controller replacement.
func (s *BackupStep) FailureReady(c *api.OpenBaoCluster, job *batch.Job, pods []core.Pod) (bool, error) {
	if err := s.ObserveFailure(c); err != nil {
		return false, err
	}
	receipt, err := readAttempt(c, job, s.failure.ManualTrigger)
	if err != nil {
		return false, err
	}
	state, err := SnapshotJobState(job.Status)
	if err != nil || state == SnapshotSucceeded || job.Status.Succeeded != 0 ||
		(s.failure.job != "" && job.UID != s.failure.job) {
		return false, fmt.Errorf("unexpected Job or result for the failed backup %s", job.Name)
	}
	key := job.Annotations["openbao.org/backup-key"]
	for _, prior := range s.history.receipts {
		if key == prior.Key || job.UID == prior.JobUID {
			return false, fmt.Errorf("failed Job %s reused an earlier backup", job.Name)
		}
	}
	if state != SnapshotFailed || s.failure.reported.IsZero() {
		return false, nil
	}
	if job.Status.Failed != 1 || !countedExecutors(job.Status) {
		return false, fmt.Errorf("expected a single failed execution of Job %s", job.Name)
	}
	if err := receipt.checkRecorded(c.Status.Backup); err != nil {
		return false, err
	}
	if err := s.input.store.checkStorageFailure(job, pods); err != nil {
		return false, err
	}
	s.failure.job, s.failure.key = job.UID, key
	return true, nil
}

// These Jobs have no retries. An expired deadline, configuration error or
// failed login cannot establish a storage failure. Exit 5 does not identify
// the provider's reason for rejecting an operation.
func (store objectStore) checkStorageFailure(job *batch.Job, pods []core.Pod) error {
	worker, _, err := finishedExecutor(job, pods, backupContainer, 5)
	if err != nil {
		return err
	}
	return store.checkExecutor(job, worker, backupContainer, job.Annotations["openbao.org/backup-key"])
}

// The backup and restore Jobs use different volume names for the same
// credential directory. A nested mount can hide one of the files.
func mountsCredentials(spec *core.PodSpec, executor *core.Container, secret string) bool {
	const dir = "/etc/bao/backup/credentials"
	// These S3 fixtures rely on the default directory. An indirect
	// environment can select another mount even with the expected Secret here.
	if len(executor.EnvFrom) != 0 {
		return false
	}
	for _, v := range executor.Env {
		if v.Name == "BACKUP_CREDENTIALS_PATH" {
			return false
		}
	}
	var name string
	for _, m := range executor.VolumeMounts {
		p := path.Clean(m.MountPath)
		if strings.HasPrefix(p, dir+"/") {
			return false
		}
		if p != dir {
			continue
		}
		if name != "" || !m.ReadOnly || m.SubPath != "" || m.SubPathExpr != "" {
			return false
		}
		name = m.Name
	}
	for _, v := range spec.Volumes {
		if name != "" && v.Name == name {
			s := v.Secret
			return s != nil && s.SecretName == secret && (s.Optional == nil || !*s.Optional) && len(s.Items) == 0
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
		if s.failure.job == "" || token == s.failure.ManualTrigger {
			return fmt.Errorf("missing failure or reused failed token")
		}
		if err := s.ObserveFailure(c); err != nil {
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
	if s.trigger == "" || a.Trigger != s.trigger || string(a.ClusterUID) != s.uid || a.JobUID == s.failure.job || a.Key == s.failure.key {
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
	if s.contract.id == S3Recovered && !s.retryPublished {
		return fmt.Errorf("retry publication was not observed")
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
	if target.Provider == "s3" && target.CredentialsSecretRef != nil {
		store.s3Secret = target.CredentialsSecretRef.Name
	}
	if target.Provider == "azure" && target.Azure != nil {
		store.account, store.bucket = target.Azure.StorageAccount, target.Azure.Container
	}
	return store
}

func (store objectStore) checkExecutor(job *batch.Job, pod *core.Pod, container, key string) error {
	// These fixtures use literal object keys. Kubelet can expand $(NAME)
	// or replace $$ before the executor reads the environment.
	if key == "" || key != strings.TrimSpace(key) || strings.Contains(key, "$") {
		return fmt.Errorf("missing or noncanonical object key for %s", job.Name)
	}
	want := map[string]string{"BACKUP_PROVIDER": store.provider, "BACKUP_BUCKET": store.bucket, "BACKUP_ENDPOINT": store.endpoint}
	switch store.provider {
	case "s3":
		if store.s3Secret == "" {
			return fmt.Errorf("missing S3 credentials for %s", job.Name)
		}
		// RustFS uses path-style requests. A virtual-host lookup failure
		// could otherwise satisfy the storage failure check.
		const pathStyle = "true"
		want["BACKUP_USE_PATH_STYLE"] = pathStyle
		if container == restoreContainer {
			want["RESTORE_USE_PATH_STYLE"] = pathStyle
		}
	case "azure":
		want["BACKUP_AZURE_STORAGE_ACCOUNT"] = store.account
		want["BACKUP_AZURE_CONTAINER"] = store.bucket
	}
	if container == backupContainer {
		want["BACKUP_KEY"] = key
	} else {
		owner := metav1.GetControllerOfNoCopy(job)
		if owner == nil {
			return fmt.Errorf("restore Job %s has no controller", job.Name)
		}
		want["RESTORE_REQUEST_NAME"] = owner.Name
		want["RESTORE_REQUEST_UID"] = string(owner.UID)
		want["RESTORE_KEY"] = key
		want["RESTORE_BUCKET"] = store.bucket
		want["RESTORE_ENDPOINT"] = store.endpoint
	}
	if err := checkStorageEnv(&job.Spec.Template.Spec, container, store.s3Secret, want); err != nil {
		return fmt.Errorf("executor Job %s: %w", job.Name, err)
	}
	if err := checkStorageEnv(&pod.Spec, container, store.s3Secret, want); err != nil {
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
		source.UID == "" || worker.UID == source.UID || c.Spec.Backup == nil || c.Spec.Backup.Retention == nil {
		return fmt.Errorf("expected a separate completed retention worker for %s", source.Name)
	}
	backup, retention := source.Spec.Template.Spec.Containers, worker.Spec.Template.Spec.Containers
	if len(backup) != 1 || backup[0].Name != backupContainer || backup[0].Image == "" ||
		len(retention) != 1 || retention[0].Image != backup[0].Image {
		return fmt.Errorf("retention worker %s must use the backup executor image from %s", worker.Name, source.Name)
	}
	run := string(source.UID)
	if worker.Labels["openbao.org/retention-run"] != run || worker.Spec.Template.Labels["openbao.org/retention-run"] != run {
		return fmt.Errorf("retention worker %s belongs to a different upload", worker.Name)
	}
	return checkStorageEnv(&worker.Spec.Template.Spec, "retention", "", map[string]string{
		"EXECUTOR_MODE":            "retention-guarded-storage",
		"RETENTION_SOURCE_JOB_UID": run,
		"RETENTION_KEY":            source.Annotations["openbao.org/backup-key"],
		"RETENTION_MAX_COUNT":      fmt.Sprint(c.Spec.Backup.Retention.MaxCount),
	})
}

// A projected or duplicate value cannot prove which object the executor used.
func checkStorageEnv(spec *core.PodSpec, container, secret string, want map[string]string) error {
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
	if secret != "" && !mountsCredentials(spec, executor, secret) {
		return fmt.Errorf("unexpected S3 credential mount on %s", container)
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
	if !singleSuccess(job) || before == nil || live.UID != before.UID || before.Spec.Backup == nil {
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
	pod, term, err := finishedExecutor(job, pods, backupContainer, 0)
	if err != nil {
		return Artifact{}, err
	}
	if err := a.store.checkExecutor(job, pod, backupContainer, a.Key); err != nil {
		return Artifact{}, err
	}
	if err := json.Unmarshal([]byte(term.Message), &a.Summary); err != nil {
		return Artifact{}, fmt.Errorf("invalid backup summary for Job %s: %w", job.Name, err)
	}
	a.PodUID = pod.UID
	return a, a.CheckCurrent(live)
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
	if err := a.checkAttempt(b); err != nil {
		return err
	}
	if b.ConsecutiveFailures != 0 || b.LastFailureReason != "" || b.LastFailureMessage != "" || b.LastFailureTime != nil {
		return fmt.Errorf("stale failure on source of Job UID %s", a.JobUID)
	}
	return nil
}

func (a Artifact) checkAttempt(b *api.BackupStatus) error {
	return (attemptReceipt{ManualTrigger: a.Trigger, Time: a.attempted, ScheduledTime: a.scheduled}).checkRecorded(b)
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
