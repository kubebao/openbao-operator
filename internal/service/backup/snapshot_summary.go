package backup

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

var snapshotDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// SnapshotReport is the backup container's termination message. Only the
// snapshot summary belongs in cluster status. The mode applies to this Job.
type SnapshotReport struct {
	api.BackupSnapshotSummary
	RetentionMode string `json:"retentionMode,omitempty"`
}

// GuardedRetentionMode identifies the capability the backup executor reports
// and the controller checks before it starts Azure or GCS retention.
func GuardedRetentionMode(provider string, azureRequireHTTPS bool) string {
	if provider == constants.StorageProviderAzure && azureRequireHTTPS {
		return constants.ExecutorModeRetentionAzureIdentity
	}
	return constants.ExecutorModeRetentionGuarded
}

func (m *Manager) snapshotSummary(ctx context.Context, job *batchv1.Job) (*api.BackupSnapshotSummary, error) {
	report, err := m.snapshotReport(ctx, job)
	if report == nil {
		return nil, err
	}
	return &report.BackupSnapshotSummary, nil
}

func (m *Manager) snapshotReport(ctx context.Context, job *batchv1.Job) (*SnapshotReport, error) {
	// Both callers verify the Job's cluster owner before reading executor evidence.
	owner := metav1.GetControllerOfNoCopy(job)
	if owner == nil || owner.Name == "" {
		return nil, nil
	}
	managed := backupJobSelector(owner.Name, constants.BackupTypeScheduled)
	if !managed.Matches(labels.Set(job.Spec.Template.Labels)) {
		return nil, nil
	}
	pods := &corev1.PodList{}
	if err := m.reader.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return nil, err
	}
	var result *SnapshotReport
	uncertainMode := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		// Check the managed identity before a report can supply or invalidate evidence.
		if !managed.Matches(labels.Set(pod.Labels)) ||
			!resourceownership.HasExactControllerOwnerReference(pod, job, batchv1.SchemeGroupVersion.WithKind("Job")) {
			continue
		}
		for _, container := range pod.Status.ContainerStatuses {
			term := container.State.Terminated
			if container.Name != ComponentBackup || term == nil || term.ExitCode != 0 {
				continue
			}
			report := parseSnapshotReport(term.Message)
			if report == nil {
				uncertainMode = true
				continue
			}
			// Admission can replace the image on the Pod alone. Its report
			// cannot establish support in the image copied from the Job.
			if report.RetentionMode != "" && !matchesRetentionSource(job, pod, report.RetentionMode) {
				uncertainMode = true
			}
			if result != nil && result.BackupSnapshotSummary != report.BackupSnapshotSummary {
				// Duplicate successful executors with conflicting observations cannot
				// provide an identity for unattended verification.
				return nil, nil
			}
			if result != nil && result.RetentionMode != report.RetentionMode {
				uncertainMode = true
			}
			result = report
		}
	}
	if result != nil && uncertainMode {
		result.RetentionMode = ""
	}
	return result, nil
}

func matchesRetentionSource(job *batchv1.Job, pod *corev1.Pod, mode string) bool {
	template := &job.Spec.Template.Spec
	if len(template.Containers) != 1 || template.Containers[0].Name != ComponentBackup || template.Containers[0].Image == "" {
		return false
	}
	expected := &template.Containers[0]
	var actual *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == ComponentBackup {
			if actual != nil {
				return false
			}
			actual = &pod.Spec.Containers[i]
		}
	}
	if actual == nil || actual.Image != expected.Image {
		return false
	}
	if mode != constants.ExecutorModeRetentionAzureIdentity {
		return true
	}
	// A Pod-only admission change must not authorize cleanup with a different
	// storage identity from the one copied from the Job template.
	want, valid := azureWriterSecret(template, expected)
	got, ok := azureWriterSecret(&pod.Spec, actual)
	return valid && ok && want == got && template.ServiceAccountName == pod.Spec.ServiceAccountName &&
		slices.Equal(retentionStorageEnv(expected.Env), retentionStorageEnv(actual.Env))
}

func parseSnapshotReport(message string) *SnapshotReport {
	if len(message) > 4096 {
		return nil
	}
	var report SnapshotReport
	if err := json.Unmarshal([]byte(message), &report); err != nil {
		// An invalid optional mode must not discard a valid legacy summary.
		if json.Unmarshal([]byte(message), &report.BackupSnapshotSummary) != nil {
			return nil
		}
		report.RetentionMode = ""
	}
	if !snapshotDigestPattern.MatchString(report.Digest) || report.Size <= 0 ||
		report.ClusterID == "" || len(report.ClusterID) > 128 || report.Version == "" || len(report.Version) > 64 {
		return nil
	}
	return &report
}
