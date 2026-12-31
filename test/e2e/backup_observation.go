//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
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

func validateManagedLifecycleJobOwnerProof(
	job *batchv1.Job,
	owner *api.OpenBaoCluster,
) error {
	if job == nil || owner == nil || owner.UID == "" {
		return fmt.Errorf("job and owner with UID are required")
	}
	if got := job.Annotations[constants.AnnotationOpenBaoOwnerUID]; got != string(owner.UID) {
		return fmt.Errorf("job %s/%s owner UID annotation = %q, want %q", job.Namespace, job.Name, got, owner.UID)
	}
	controllerRef := metav1.GetControllerOfNoCopy(job)
	if controllerRef == nil {
		return fmt.Errorf("job %s/%s has no controller owner reference", job.Namespace, job.Name)
	}
	if controllerRef.APIVersion != api.GroupVersion.String() ||
		controllerRef.Kind != "OpenBaoCluster" ||
		controllerRef.Name != owner.Name ||
		controllerRef.UID != owner.UID {
		return fmt.Errorf(
			"job %s/%s controller owner = %s %s/%s with UID %q, want OpenBaoCluster %s/%s with UID %q",
			job.Namespace,
			job.Name,
			controllerRef.Kind,
			owner.Namespace,
			controllerRef.Name,
			controllerRef.UID,
			owner.Namespace,
			owner.Name,
			owner.UID,
		)
	}
	return nil
}

func (o backupObservation) newJob(jobs []batchv1.Job) (*batchv1.Job, error) {
	var selected *batchv1.Job
	for i := range jobs {
		job := &jobs[i]
		if err := validateManagedLifecycleJobOwnerProof(job, o.cluster); err != nil {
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
		return nil, fmt.Errorf("no new backup Job exists for %s/%s", o.cluster.Namespace, o.cluster.Name)
	}
	return selected, nil
}

func (o backupObservation) successfulJob(expected, current *batchv1.Job, cluster *api.OpenBaoCluster) error {
	if current.UID != expected.UID || current.Name != expected.Name || current.Namespace != expected.Namespace {
		return fmt.Errorf("backup Job identity changed while waiting for completion")
	}
	if err := validateManagedLifecycleJobOwnerProof(current, o.cluster); err != nil {
		return err
	}
	if current.Status.Succeeded == 0 {
		return fmt.Errorf("backup Job %s/%s has not succeeded", current.Namespace, current.Name)
	}
	key := expected.Annotations[backupKeyAnnotation]
	if key == "" || current.Annotations[backupKeyAnnotation] != key {
		return fmt.Errorf("backup Job object key is missing or changed")
	}
	if cluster.UID != o.cluster.UID || cluster.Status.Backup == nil || cluster.Status.Backup.LastBackupName != key {
		return fmt.Errorf("source cluster has not recorded this Job's successful backup")
	}
	if cluster.Status.Backup.LastHandledManualTrigger != o.manualTrigger {
		return fmt.Errorf("source cluster has not recorded the expected backup trigger")
	}
	// Callers can restore or remove the source next. Do not race the retention
	// executor, whose termination evidence must remain available to the controller.
	if cluster.Status.OperationLock != nil ||
		(cluster.Status.Backup.Retention != nil && cluster.Status.Backup.Retention.Active != nil) {
		return fmt.Errorf("backup or retention operation has not released the source")
	}
	return nil
}

func backupExecutorReportedSize(ctx context.Context, c client.Reader, job *batchv1.Job) (int64, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return 0, fmt.Errorf("list backup executor Pods: %w", err)
	}
	var size int64
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, job) {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			terminated := status.State.Terminated
			if status.Name != constants.ComponentBackup || terminated == nil || terminated.ExitCode != 0 {
				continue
			}
			var report api.BackupSnapshotSummary
			if err := json.Unmarshal([]byte(terminated.Message), &report); err != nil {
				return 0, fmt.Errorf("decode backup executor report: %w", err)
			}
			if report.Size <= 0 || (size != 0 && size != report.Size) {
				return 0, fmt.Errorf("backup Job %s/%s reported invalid or conflicting sizes", job.Namespace, job.Name)
			}
			size = report.Size
		}
	}
	if size == 0 {
		return 0, fmt.Errorf("no successful executor report for backup Job %s/%s", job.Namespace, job.Name)
	}
	return size, nil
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

const (
	maxBackupLogBytes      = 64 * 1024
	maxBackupProgressLines = 60

	backupPhasePattern = `(leader_discovery|authentication|storage_open|source_check|snapshot|upload|` +
		`object_metadata|cleanup|source_recheck)`
	backupElapsedPattern = ` elapsed=([0-9]{1,4}h)?([0-9]{1,2}m)?[0-9]{1,3}(\.[0-9]{1,3})?m?s`
	backupBytesPattern   = ` bytes=[0-9]{1,19}`
)

// backupProgressLine matches a complete phase line of the backup executor and nothing else.
var backupProgressLine = regexp.MustCompile(`^backup progress: phase=` + backupPhasePattern + ` status=(started|` +
	`(completed|failed)` + backupElapsedPattern + `(` + backupBytesPattern + `)?|` +
	`running` + backupElapsedPattern + `(` + backupBytesPattern + ` waiting_for=(openbao|storage|snapshot|upload))?` +
	` last_completed=(none|` + backupPhasePattern + `))\n$`)

// reportedContainerReasons are the kubelet's fixed reason codes. A runtime can set other text.
var reportedContainerReasons = []string{
	"Completed", "ContainerCannotRun", "ContainerCreating", "CrashLoopBackOff", "CreateContainerConfigError",
	"CreateContainerError", "ErrImageNeverPull", "ErrImagePull", "Error", "ImagePullBackOff", "InvalidImageName",
	"OOMKilled", "PodInitializing", "RunContainerError", "StartError",
}

// recordBackupProgress reports the state of OpenBao and object storage with the executor's phases.
// Call it before cleanup removes the backup Pod. It never fails the spec.
func recordBackupProgress(ctx context.Context, cfg *rest.Config, c client.Client, cluster client.ObjectKey) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var clusterPods, storagePods corev1.PodList
	clusterErr := c.List(ctx, &clusterPods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{constants.LabelOpenBaoCluster: cluster.Name})
	storageErr := c.List(ctx, &storagePods, client.InNamespace(rustfsName), client.MatchingLabels{"app": rustfsName})
	backends := backendState("openbao", constants.ContainerBao, clusterPods.Items, clusterErr) + "\n" +
		backendState("storage", rustfsName, storagePods.Items, storageErr)

	var progress []string
	clientset, err := kubernetes.NewForConfig(cfg)
	for i := range clusterPods.Items {
		pod := &clusterPods.Items[i]
		if err != nil || pod.Labels[constants.LabelOpenBaoComponent] != "backup" {
			continue
		}
		logs, logErr := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name,
			&corev1.PodLogOptions{LimitBytes: ptr.To(int64(maxBackupLogBytes))}).DoRaw(ctx)
		if logErr != nil {
			progress = append(progress, "backup progress unavailable")
			continue
		}
		progress = append(progress, backupProgressLines(string(logs))...)
	}
	if len(progress) == 0 {
		progress = []string{"backup progress not found"}
	}
	ginkgo.AddReportEntry("backup-progress", backends+"\n"+strings.Join(progress, "\n"))
}

// backupProgressLines keeps only complete phase lines with known fields and values. Other lines can name
// objects and addresses.
func backupProgressLines(logs string) []string {
	var lines []string
	for line := range strings.Lines(logs) {
		if backupProgressLine.MatchString(line) {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines[max(0, len(lines)-maxBackupProgressLines):]
}

// backendState summarizes the Pods that run the container without their names, addresses or messages.
func backendState(backend, container string, pods []corev1.Pod, err error) string {
	if err != nil {
		return "backend=" + backend + " state=unavailable"
	}
	var found, ready int
	var restarts int32
	var reasons []string
	addReason := func(reason string) {
		if !slices.Contains(reportedContainerReasons, reason) {
			reason = "other"
		}
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	for i := range pods {
		for _, status := range pods[i].Status.ContainerStatuses {
			if status.Name != container {
				continue
			}
			found++
			restarts += status.RestartCount
			if status.Ready {
				ready++
			}
			if waiting := status.State.Waiting; waiting != nil {
				addReason(waiting.Reason)
			}
			if last := status.LastTerminationState.Terminated; last != nil {
				addReason(last.Reason)
			}
		}
	}
	return fmt.Sprintf("backend=%s pods=%d ready=%d restarts=%d reasons=%v", backend, found, ready, restarts, reasons)
}
