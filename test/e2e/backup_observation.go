//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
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
		if err := checkJobOwner(job, o.cluster); err != nil {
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
	if err := checkJobOwner(current, o.cluster); err != nil {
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
	result := kube.JobTerminalCondition(current)
	if result == batchv1.JobFailed || cluster.UID != o.cluster.UID || cluster.DeletionTimestamp != nil {
		return fmt.Errorf("backup Job %s failed or lost its source", current.Name)
	}
	b := cluster.Status.Backup
	if result != batchv1.JobComplete || b == nil ||
		b.LastBackupName != expected.Annotations[backupKeyAnnotation] || b.LastHandledManualTrigger != o.manualTrigger || idleBackupSource(cluster) != nil {
		return errBackupPending
	}
	return nil
}

func (o backupObservation) awaitSuccess(ctx context.Context, c client.Reader, expected *batchv1.Job, interval, timeout time.Duration) (*api.OpenBaoCluster, error) {
	var cluster *api.OpenBaoCluster
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		job := &batchv1.Job{}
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
	return cluster, err
}

// A matching Job name alone is not ownership.
func checkJobOwner(job *batchv1.Job, owner *api.OpenBaoCluster) error {
	if job.Namespace != owner.Namespace || !metav1.IsControlledBy(job, owner) || job.Annotations[constants.AnnotationOpenBaoOwnerUID] != string(owner.UID) {
		return fmt.Errorf("job %s/%s does not belong to cluster %s UID %q", job.Namespace, job.Name, owner.Name, owner.UID)
	}
	return nil
}

// failedBackup follows every status update around one failed attempt. The
// failure counts once and the previous snapshot stays on record until a later
// backup succeeds, also when another controller takes over.
type failedBackup struct {
	before            api.BackupStatus
	failed, recovered bool
}

func (f *failedBackup) observe(c *api.OpenBaoCluster) error {
	b := c.Status.Backup
	if b == nil {
		return fmt.Errorf("backup status disappeared")
	}
	switch {
	case f.failed && b.SuccessfulBackups == f.before.SuccessfulBackups+1 && b.LastBackupName != f.before.LastBackupName:
		f.recovered = true
		if b.ConsecutiveFailures != 0 || b.LastFailureReason != "" || b.LastFailureMessage != "" || b.LastFailureTime != nil {
			return fmt.Errorf("the successful backup did not clear the earlier failure")
		}
	case f.recovered || b.SuccessfulBackups != f.before.SuccessfulBackups || b.LastBackupName != f.before.LastBackupName ||
		!equality.Semantic.DeepEqual(b.LatestSnapshot, f.before.LatestSnapshot):
		return fmt.Errorf("the previous successful snapshot changed without a successful backup")
	case b.ConsecutiveFailures > 1 || f.failed && b.ConsecutiveFailures == 0:
		return fmt.Errorf("one failed attempt was recorded as %d consecutive failures", b.ConsecutiveFailures)
	default:
		f.failed = b.ConsecutiveFailures == 1
	}
	return nil
}
