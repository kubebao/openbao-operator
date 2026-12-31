//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/e2e/framework"
	"github.com/kubebao/openbao-operator/test/e2e/journey"
)

const backupKeyAnnotation = "openbao.org/backup-key"

// Manual-backup fixtures keep automatic execution outside the suite's duration.
// The dedicated scheduled source retains its real first-deadline witness.
func manualBackupSchedule(now time.Time) string {
	deadline := now.UTC().Add(12 * time.Hour).Truncate(time.Minute)
	return fmt.Sprintf("%d %d * * *", deadline.Minute(), deadline.Hour())
}

// backupObservation binds a backup to its source UID, a new Job UID, and its
// executor's object key. Earlier successful Jobs cannot satisfy this observation.
type backupObservation struct {
	cluster         *api.OpenBaoCluster
	previousJobUIDs map[types.UID]bool
	manualTrigger   string
}

func backupJobLabels(clusterName string) client.MatchingLabels {
	return client.MatchingLabels{
		constants.LabelAppManagedBy:      constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoComponent:  "backup",
		constants.LabelOpenBaoBackupType: constants.BackupTypeScheduled,
		constants.LabelOpenBaoCluster:    clusterName,
	}
}

// Contention tests also request backups while the cluster is locked.
func triggerManualBackup(ctx context.Context, c client.Client, source *api.OpenBaoCluster) error {
	return patchManualBackupTrigger(ctx, c, source, time.Now().UTC().Format(time.RFC3339Nano), nil)
}

// A conflict rejects a write. An uncertain reply can mean the controller
// already consumed the trigger. Keep the token and recheck the original UID.
func patchManualBackupTrigger(ctx context.Context, c client.Client, source *api.OpenBaoCluster, token string,
	check func(*api.OpenBaoCluster) error,
) error {
	if source.UID == "" || token == "" {
		return fmt.Errorf("backup requires a source UID and trigger")
	}
	key := client.ObjectKeyFromObject(source)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &api.OpenBaoCluster{}
		if err := c.Get(ctx, key, live); err != nil {
			return fmt.Errorf("get backup source %s: %w", key, err)
		}
		if live.UID != source.UID || live.DeletionTimestamp != nil {
			return fmt.Errorf("lost backup source %s UID %s", key, source.UID)
		}
		if live.Annotations[constants.AnnotationTriggerBackup] != "" {
			return fmt.Errorf("backup source %s already has a pending trigger", key)
		}
		if check != nil {
			if err := check(live); err != nil {
				return err
			}
		}
		before := live.DeepCopy()
		if live.Annotations == nil {
			live.Annotations = make(map[string]string)
		}
		live.Annotations[constants.AnnotationTriggerBackup] = token
		result, err := patchClusterOnce(ctx, c, before, live)
		if err != nil {
			return err
		}
		if result.Annotations[constants.AnnotationTriggerBackup] != token &&
			(result.Status.Backup == nil || result.Status.Backup.LastHandledManualTrigger != token) {
			return fmt.Errorf("cannot confirm manual backup trigger on %s", key)
		}
		return nil
	})
}

// Request another reconciliation only for the backup we just submitted.
// The controller may already have consumed its trigger.
func (o backupObservation) requestReconcile(ctx context.Context, c client.Client) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &api.OpenBaoCluster{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(o.cluster), live); err != nil {
			return err
		}
		pending := live.Annotations[constants.AnnotationTriggerBackup]
		handled := live.Status.Backup != nil && live.Status.Backup.LastHandledManualTrigger == o.manualTrigger
		if live.UID != o.cluster.UID || live.Generation != o.cluster.Generation || o.manualTrigger == "" ||
			(pending != o.manualTrigger && (pending != "" || !handled)) {
			return fmt.Errorf("backup request changed before reconcile")
		}
		before := live.DeepCopy()
		if live.Annotations == nil {
			live.Annotations = make(map[string]string)
		}
		live.Annotations[framework.ReconcileTriggerAnnotationKey] = o.manualTrigger
		result, err := patchClusterOnce(ctx, c, before, live)
		if err != nil {
			return err
		}
		if result.Annotations[framework.ReconcileTriggerAnnotationKey] != o.manualTrigger {
			return fmt.Errorf("unconfirmed backup reconciliation request")
		}
		return nil
	})
}

// Freeze attempt and retention evidence across conflicts. Changes to the next
// deadline or a restore drill do not establish another backup attempt.
func backupHistory(c *api.OpenBaoCluster) api.BackupStatus {
	if c.Status.Backup == nil {
		return api.BackupStatus{}
	}
	b := *c.Status.Backup
	b.NextScheduledBackup, b.RestoreTest = nil, nil
	return b
}

func idleBackupSource(c *api.OpenBaoCluster) error {
	if c.Status.OperationLock != nil || c.Annotations[constants.AnnotationTriggerBackup] != "" ||
		(c.Status.ControllerState != nil && c.Status.ControllerState.Backup != nil) ||
		(c.Status.Backup != nil && c.Status.Backup.Retention != nil && c.Status.Backup.Retention.Active != nil) {
		return fmt.Errorf("backup source %s is not idle", c.Name)
	}
	return nil
}

func (o backupObservation) checkSource(live *api.OpenBaoCluster) error {
	if live.UID != o.cluster.UID || live.DeletionTimestamp != nil || live.Generation != o.cluster.Generation ||
		!equality.Semantic.DeepEqual(live.Spec.Backup, o.cluster.Spec.Backup) ||
		!equality.Semantic.DeepEqual(backupHistory(live), backupHistory(o.cluster)) {
		return fmt.Errorf("backup source %s or its attempt history changed", live.Name)
	}
	return idleBackupSource(live)
}

func captureBackupObservation(ctx context.Context, c client.Client, cluster *api.OpenBaoCluster) (backupObservation, error) {
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, client.InNamespace(cluster.Namespace), backupJobLabels(cluster.Name)); err != nil {
		return backupObservation{}, fmt.Errorf("list previous backup Jobs: %w", err)
	}
	observation := backupObservation{cluster: cluster.DeepCopy(), previousJobUIDs: make(map[types.UID]bool)}
	for i := range jobs.Items {
		observation.previousJobUIDs[jobs.Items[i].UID] = true
	}
	return observation, nil
}

var errNoBackupJob = errors.New("no new backup Job")

// Only absence can turn into a match. Do not retry an ambiguous list until
// one of the competing Jobs disappears.
func (o backupObservation) awaitJob(ctx context.Context, c client.Reader, interval, timeout time.Duration) (*batchv1.Job, error) {
	var job *batchv1.Job
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		var jobs batchv1.JobList
		if err := c.List(ctx, &jobs, client.InNamespace(o.cluster.Namespace), backupJobLabels(o.cluster.Name)); err != nil {
			return false, err
		}
		var err error
		job, err = o.newJob(jobs.Items)
		if errors.Is(err, errNoBackupJob) {
			return false, nil
		}
		return err == nil, err
	})
	return job, err
}

func (o backupObservation) newJob(jobs []batchv1.Job) (*batchv1.Job, error) {
	var selected *batchv1.Job
	for i := range jobs {
		job := &jobs[i]
		if err := journey.CheckJobOwner(job, o.cluster); err != nil {
			return nil, err
		}
		if o.previousJobUIDs[job.UID] {
			continue
		}
		if job.UID == "" || job.Namespace != o.cluster.Namespace || job.Annotations[backupKeyAnnotation] == "" {
			return nil, fmt.Errorf("new backup Job %s/%s lacks its UID, namespace, or object key", job.Namespace, job.Name)
		}
		if selected != nil {
			return nil, fmt.Errorf("multiple new backup Jobs exist for %s/%s", o.cluster.Namespace, o.cluster.Name)
		}
		selected = job.DeepCopy()
	}
	if selected == nil {
		return nil, fmt.Errorf("%w for %s/%s", errNoBackupJob, o.cluster.Namespace, o.cluster.Name)
	}
	return selected, nil
}

func (o backupObservation) sameJob(expected, current *batchv1.Job) error {
	if current.UID != expected.UID || current.Name != expected.Name || current.Namespace != expected.Namespace || current.DeletionTimestamp != nil {
		return fmt.Errorf("backup Job identity changed while waiting for completion")
	}
	if err := journey.CheckJobOwner(current, o.cluster); err != nil {
		return err
	}
	key := expected.Annotations[backupKeyAnnotation]
	if key == "" || current.Annotations[backupKeyAnnotation] != key || current.Annotations["kubebao.org/backup-attempt"] != expected.Annotations["kubebao.org/backup-attempt"] {
		return fmt.Errorf("backup Job object key or attempt is missing or changed")
	}
	return nil
}

var errBackupPending = errors.New("backup Job has not succeeded or the source is still settling")

// Only normal startup, status lag and retention can settle on a later read.
// A single observation of another Job or source fails this attempt.
func (o backupObservation) successfulJob(expected, current *batchv1.Job, cluster *api.OpenBaoCluster) error {
	if err := o.sameJob(expected, current); err != nil {
		return err
	}
	state, err := journey.SnapshotJobState(current.Status)
	if err != nil {
		return err
	}
	if state == journey.SnapshotFailed || cluster.UID != o.cluster.UID || cluster.DeletionTimestamp != nil {
		return fmt.Errorf("backup Job %s failed or lost its source", current.Name)
	}
	b := cluster.Status.Backup
	if state != journey.SnapshotSucceeded || current.Status.Succeeded == 0 || b == nil ||
		b.LastBackupName != expected.Annotations[backupKeyAnnotation] || b.LastHandledManualTrigger != o.manualTrigger || idleBackupSource(cluster) != nil {
		return errBackupPending
	}
	return nil
}

func (o backupObservation) awaitSuccess(ctx context.Context, c client.Reader, expected *batchv1.Job, interval, timeout time.Duration) (*api.OpenBaoCluster, *batchv1.Job, error) {
	var cluster *api.OpenBaoCluster
	var job *batchv1.Job
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		job = &batchv1.Job{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(expected), job); err != nil {
			return false, err
		}
		cluster = &api.OpenBaoCluster{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(o.cluster), cluster); err != nil {
			return false, err
		}
		err := o.successfulJob(expected, job, cluster)
		if errors.Is(err, errBackupPending) {
			return false, nil
		}
		return err == nil, err
	})
	return cluster, job, err
}

// A label selector would hide a second controlled Pod with missing labels.
// The journey verifies the owner before it uses any executor result.
func listBackupPods(ctx context.Context, c client.Reader, job *batchv1.Job) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace)); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// Drain the status history even if the request finished while the controller
// was being replaced. The Job and the reported failure must agree.
func (o backupObservation) failedJob(ctx context.Context, c client.Reader, expected *batchv1.Job, step *journey.BackupStep, history *objectHistory[*api.OpenBaoCluster]) (bool, error) {
	job := &batchv1.Job{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(expected), job); err != nil {
		return false, err
	}
	if err := o.sameJob(expected, job); err != nil {
		return false, err
	}
	live := &api.OpenBaoCluster{}
	if err := history.readThrough(ctx, c, live, step.ObserveFailure); err != nil {
		return false, err
	}
	pods, err := listBackupPods(ctx, c, job)
	if err != nil {
		return false, err
	}
	ready, err := step.FailureReady(live, job, pods)
	return ready && idleBackupSource(live) == nil, err
}

// Only the policy and generation may change between the accepted edit
// and the next trigger. Do not adopt a newer attempt as the starting point.
func (o backupObservation) afterPolicy(policy *api.BackupSchedule) backupObservation {
	expected := o.cluster.DeepCopy()
	expected.Generation++
	expected.Spec.Backup = policy.DeepCopy()
	return backupObservation{cluster: expected}
}

// Check the injected and repaired values on each attempt to submit a trigger.
func checkBackupCredentials(ctx context.Context, c client.Reader, source *api.OpenBaoCluster, want *corev1.Secret) error {
	if source.Spec.Backup == nil || source.Spec.Backup.Target.CredentialsSecretRef == nil || source.Spec.Backup.Target.CredentialsSecretRef.Name != want.Name || source.Namespace != want.Namespace {
		return fmt.Errorf("backup credential reference changed on %s", source.Name)
	}
	current := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(want), current); err != nil {
		return err
	}
	if current.UID != want.UID || want.UID == "" || current.DeletionTimestamp != nil || !equality.Semantic.DeepEqual(current.Data, want.Data) {
		return fmt.Errorf("backup credentials no longer match the expected value on %s", want.Name)
	}
	return nil
}

// The scheduled cluster can advance its deadline while the manual
// fixture runs. Its identity and separate credential source must remain.
func checkScheduledIsolation(ctx context.Context, c client.Reader, scheduled *api.OpenBaoCluster, want, manual *corev1.Secret) error {
	live := &api.OpenBaoCluster{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(scheduled), live); err != nil {
		return err
	}
	if scheduled.UID == "" || live.UID != scheduled.UID || live.DeletionTimestamp != nil || want.Name == manual.Name || want.UID == manual.UID {
		return fmt.Errorf("lost isolated scheduled backup source %s", scheduled.Name)
	}
	return checkBackupCredentials(ctx, c, live, want)
}

// Only the manual S3 source uses these credentials. Cleanup can restore
// the injected value, but must never overwrite someone else's edit.
func editBackupCredentials(ctx context.Context, c client.Client, from, to *corev1.Secret, authorize func() error) error {
	live := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(from), live); err != nil {
		return err
	}
	if from.UID == "" || live.UID != from.UID || live.DeletionTimestamp != nil {
		return fmt.Errorf("lost backup credentials object %s", from.Name)
	}
	if authorize == nil && equality.Semantic.DeepEqual(live.Data, to.Data) {
		return nil
	}
	if !equality.Semantic.DeepEqual(live.Data, from.Data) {
		return fmt.Errorf("backup credentials changed outside this attempt")
	}
	if authorize != nil {
		if err := authorize(); err != nil {
			return err
		}
	}
	before := live.DeepCopy()
	live.Data = to.DeepCopy().Data
	if err := c.Patch(ctx, live, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("could not confirm backup credential edit on %s", from.Name)
	}
	if live.UID != from.UID || !equality.Semantic.DeepEqual(live.Data, to.Data) {
		return fmt.Errorf("backup credential edit did not persist on %s", from.Name)
	}
	return nil
}

// Apply the requested policy once to the idle source whose attempts we
// recorded. A conflict can refresh the version, never the expected history.
func (o backupObservation) editPolicy(ctx context.Context, c client.Client, policy *api.BackupSchedule, run *journey.Execution, action journey.Action) error {
	key := client.ObjectKeyFromObject(o.cluster)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &api.OpenBaoCluster{}
		if err := c.Get(ctx, key, live); err != nil {
			return err
		}
		if err := o.checkSource(live); err != nil {
			return err
		}
		if err := run.Permit(action, string(live.UID)); err != nil {
			return err
		}
		before := live.DeepCopy()
		live.Spec.Backup = policy.DeepCopy()
		updated, err := patchClusterOnce(ctx, c, before, live)
		if err != nil {
			return err
		}
		if updated.Generation != before.Generation+1 || !equality.Semantic.DeepEqual(updated.Spec.Backup, policy) {
			return fmt.Errorf("cannot confirm backup policy edit on %s", key)
		}
		return nil
	})
}

func newScheduledBackupCluster(source *api.OpenBaoCluster, now time.Time) (*api.OpenBaoCluster, time.Time) {
	scheduled := source.DeepCopy()
	scheduled.ObjectMeta = metav1.ObjectMeta{Name: "s3-scheduled-cluster", Namespace: source.Namespace}
	scheduled.Status = api.OpenBaoClusterStatus{}
	scheduled.Spec.Replicas = 1
	scheduled.Spec.ReadReplicas = nil
	// Retain the real cron wait and leave time to observe its persisted deadline.
	deadline := now.UTC().Add(3 * time.Minute).Truncate(time.Minute)
	scheduled.Spec.Backup.Schedule = fmt.Sprintf("%d %d * * *", deadline.Minute(), deadline.Hour())
	return scheduled, deadline
}

func validateInitialBackupSchedule(cluster *api.OpenBaoCluster, deadline, now time.Time) error {
	if !now.Before(deadline) {
		return fmt.Errorf("first scheduled deadline passed before the initial observation")
	}
	b := cluster.Status.Backup
	if b == nil || b.NextScheduledBackup == nil || !b.NextScheduledBackup.Time.Equal(deadline) {
		return fmt.Errorf("first scheduled deadline has not been persisted")
	}
	if b.LastAttemptTime != nil || b.LastBackupName != "" || b.LastHandledManualTrigger != "" ||
		cluster.Annotations[constants.AnnotationTriggerBackup] != "" {
		return fmt.Errorf("scheduled fixture already has an attempt, backup, or manual trigger")
	}
	return nil
}

func validateScheduledBackupAttempt(cluster *api.OpenBaoCluster, deadline time.Time) error {
	b := cluster.Status.Backup
	if b == nil || b.LastAttemptTime == nil || b.LastAttemptTime.Time.Before(deadline) ||
		b.LastAttemptScheduledTime == nil || !b.LastAttemptScheduledTime.Time.Equal(deadline) {
		return fmt.Errorf("backup has not executed at the original scheduled deadline")
	}
	if b.LastHandledManualTrigger != "" || cluster.Annotations[constants.AnnotationTriggerBackup] != "" {
		return fmt.Errorf("scheduled fixture received a manual backup trigger")
	}
	return nil
}
