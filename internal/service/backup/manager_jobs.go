package backup

import (
	"context"
	"encoding/json"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func backupJobSelector(clusterName, backupType string) labels.Selector {
	return labels.SelectorFromSet(map[string]string{
		constants.LabelAppInstance:       clusterName,
		constants.LabelAppManagedBy:      constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:    clusterName,
		constants.LabelOpenBaoComponent:  ComponentBackup,
		constants.LabelOpenBaoBackupType: backupType,
	})
}

// hasPreUpgradeBackupJob checks if there's a pre-upgrade backup job running or pending for this cluster.
// This is used to prevent regular scheduled backups from starting when an upgrade is initiating.
func (m *Manager) hasPreUpgradeBackupJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	jobList := &batchv1.JobList{}
	labelSelector := backupJobSelector(cluster.Name, constants.BackupTypePreUpgrade)
	if err := m.reader.List(ctx, jobList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabelsSelector{Selector: labelSelector},
	); err != nil {
		return false, fmt.Errorf("failed to list pre-upgrade backup jobs: %w", err)
	}

	// Check if there's a running or pending job (not yet succeeded or failed).
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if err := opslifecycle.RequireManagedJobOwner(
			"observe pre-upgrade backup",
			job,
			cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
		); err != nil {
			return false, err
		}
		// A superseded snapshot can still have a running Pod after the
		// deadline is set. A failed Pod can also be awaiting a retry.
		if kube.JobTerminalCondition(job) == "" {
			return true, nil
		}
	}

	return false, nil
}

type backupJobObservation struct {
	// All selections reference the same read-only API list. The exact
	// scheduled name is known only after checking for pending recovery.
	listed             []batchv1.Job
	activeJob          *batchv1.Job
	operationJob       *batchv1.Job
	operationActive    bool
	mostRecentTerminal *batchv1.Job
	pendingTerminal    *batchv1.Job
}

// observeBackupJobs reads active and terminal Job state from one live API snapshot.
func (m *Manager) observeBackupJobs(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (backupJobObservation, error) {
	jobList := &batchv1.JobList{}
	labelSelector := backupJobSelector(cluster.Name, constants.BackupTypeScheduled)
	if err := m.reader.List(ctx, jobList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabelsSelector{Selector: labelSelector},
	); err != nil {
		return backupJobObservation{}, fmt.Errorf("failed to list backup jobs: %w", err)
	}

	observation := backupJobObservation{listed: jobList.Items}
	reservation := heldBackupReservation(cluster)
	for i := range jobList.Items {
		job := &jobList.Items[i]
		if err := opslifecycle.RequireManagedJobOwner(
			"observe backup",
			job,
			cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
		); err != nil {
			return backupJobObservation{}, err
		}
		active := !kube.JobSucceeded(job) && !kube.JobFailed(job)
		if reservation.phaseFor(job.Name) != backupUnbound {
			observation.operationJob = job
			observation.operationActive = active
		}
		if active {
			if observation.activeJob == nil || job.CreationTimestamp.Before(&observation.activeJob.CreationTimestamp) ||
				(job.CreationTimestamp.Equal(&observation.activeJob.CreationTimestamp) && job.Name < observation.activeJob.Name) {
				observation.activeJob = job
			}
			continue
		}
		if backupTerminalNeedsProcessing(cluster, job) && newerTerminalJob(job, observation.pendingTerminal) {
			observation.pendingTerminal = job
		}
		if newerTerminalJob(job, observation.mostRecentTerminal) {
			observation.mostRecentTerminal = job
		}
	}
	return observation, nil
}

// A collision may be older than the most recent terminal Job. This check
// can only veto reservation. Submission still requires a fresh read.
func (jobs backupJobObservation) checkExistingReceipt(cluster *openbaov1alpha1.OpenBaoCluster, name string) error {
	for i := range jobs.listed {
		job := &jobs.listed[i]
		if job.Name == name {
			_, err := decodeBackupAttempt(cluster, job)
			return err
		}
	}
	return nil
}

// An old manual request may still need acknowledgement. Replaying its
// outcome must not replace a later failure that status already records.
func (jobs backupJobObservation) hasNewerRecordedFailure(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	if job == nil || job == jobs.mostRecentTerminal || kube.JobSucceeded(job) || !kube.JobFailed(job) {
		return false
	}
	// A third, unprocessed Job can be the newest in this list. Compare
	// against the failure actually recorded, in either list order.
	for i := range jobs.listed {
		later := &jobs.listed[i]
		if newerTerminalJob(later, job) && kube.JobFailed(later) && !kube.JobSucceeded(later) &&
			backupFailureMatches(cluster.Status.Backup, backupFailureDiagnostic(cluster, later)) {
			return true
		}
	}
	return false
}

// Jobs can have the same second-resolution creation time. Break ties by
// name so list ordering cannot change which result a restart processes.
func newerTerminalJob(job, previous *batchv1.Job) bool {
	return previous == nil || job.CreationTimestamp.After(previous.CreationTimestamp.Time) ||
		(job.CreationTimestamp.Equal(&previous.CreationTimestamp) && job.Name < previous.Name)
}

// A pending request must recover its retained terminal receipt even when a
// newer completed backup makes that Job's snapshot outcome stale.
func backupTerminalNeedsProcessing(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	if token := manualTriggerToken(cluster); token != "" {
		// An invalid timestamp cannot hide a request token. The full receipt
		// must still pass validation before the controller accepts the request.
		var receipt struct {
			ManualTrigger string `json:"manualTrigger"`
		}
		if err := json.Unmarshal([]byte(job.Annotations[backupAttemptAnnotation]), &receipt); err == nil &&
			receipt.ManualTrigger == token {
			return true
		}
	}
	return backupSuccessNeedsProcessing(cluster, job)
}

func backupSuccessNeedsProcessing(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) bool {
	if job == nil || !kube.JobSucceeded(job) {
		return false
	}
	status := cluster.Status.Backup
	if status == nil {
		return true
	}
	if status.LastBackupName != job.Annotations["openbao.org/backup-key"] {
		return status.LastBackupTime == nil || !job.CreationTimestamp.Before(status.LastBackupTime)
	}
	if cluster.Spec.Backup == nil || cluster.Spec.Backup.Retention == nil || job.UID == "" {
		return false
	}
	policy := cluster.Spec.Backup.Retention
	if policy.MaxCount == 0 && policy.MaxAge == "" {
		return false
	}
	return status.Retention == nil || status.Retention.Last == nil || status.Retention.Last.SourceJobUID != job.UID
}
