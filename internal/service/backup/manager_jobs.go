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

	observation := backupJobObservation{}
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
			observation.operationJob = job.DeepCopy()
			observation.operationActive = active
		}
		if active {
			if observation.activeJob == nil || job.CreationTimestamp.Before(&observation.activeJob.CreationTimestamp) ||
				(job.CreationTimestamp.Equal(&observation.activeJob.CreationTimestamp) && job.Name < observation.activeJob.Name) {
				observation.activeJob = job.DeepCopy()
			}
			continue
		}
		if backupTerminalNeedsProcessing(cluster, job) && newerTerminalJob(job, observation.pendingTerminal) {
			observation.pendingTerminal = job.DeepCopy()
		}
		if newerTerminalJob(job, observation.mostRecentTerminal) {
			observation.mostRecentTerminal = job.DeepCopy()
		}
	}
	return observation, nil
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
