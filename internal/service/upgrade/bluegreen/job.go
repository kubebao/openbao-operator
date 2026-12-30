package bluegreen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const (
	jobNamePrefix = "upgrade-"
)

type JobResult = upgrade.JobResult

type buildJobFunc func(jobName string) (*batchv1.Job, error)

// Check the snapshot reservation before preparing its runtime and again
// immediately before creating a Job.
func (m *Manager) checkSnapshotExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if bg := cluster.Status.BlueGreen; bg != nil && bg.Commitment != nil {
		return m.checkLiveExecution(ctx, cluster)
	}
	return nil
}

func (m *Manager) ensureJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	jobName string,
	build buildJobFunc,
	createLogKeysAndValues ...any,
) (*JobResult, error) {
	if build == nil {
		return nil, fmt.Errorf("build function is required")
	}
	if cluster == nil {
		return nil, fmt.Errorf("cluster is required")
	}
	if jobName == "" {
		return nil, fmt.Errorf("jobName is required")
	}
	reader := m.executionReader()
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: jobName}
	read := func(action string) (*batchv1.Job, error) {
		return opslifecycle.ReadManagedJob(ctx, reader, key, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), action)
	}
	job, err := read("observe blue-green upgrade")
	if err == nil {
		return jobResultFromJob(job), nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get Job %s/%s: %w", cluster.Namespace, jobName, err)
	}

	built, err := build(jobName)
	if err != nil {
		return nil, err
	}
	if err := opslifecycle.PrepareManagedJobOwner(built, cluster, m.scheme); err != nil {
		return nil, fmt.Errorf("failed to prepare Job ownership %s/%s: %w", cluster.Namespace, jobName, err)
	}
	if err := m.checkSnapshotExecution(ctx, cluster); err != nil {
		return nil, err
	}
	logger.Info("Creating Job", append([]any{"job", jobName}, createLogKeysAndValues...)...)
	err = m.client.Create(ctx, built)
	if err == nil {
		return &JobResult{Name: jobName, Exists: true, Running: true}, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create Job %s/%s: %w", cluster.Namespace, jobName, err)
	}
	existing, err := read("use existing blue-green upgrade")
	if err != nil {
		return nil, fmt.Errorf("job create collided with an untrusted existing Job: %w", err)
	}
	logger.V(1).Info("Job already exists after create attempt; ownership verified", "job", jobName)
	return jobResultFromJob(existing), nil
}

func jobResultFromJob(job *batchv1.Job) *JobResult {
	result := &JobResult{Name: job.Name, Exists: true}
	switch {
	case kube.JobSucceeded(job):
		result.Succeeded = true
	case kube.JobFailed(job):
		result.Failed = true
	default:
		result.Running = true
	}
	return result
}

func preUpgradeSnapshotJobName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster != nil && cluster.Status.BlueGreen != nil {
		return snapshotJobName(cluster, cluster.Status.BlueGreen.OperationID)
	}
	return snapshotJobName(cluster, "")
}

func snapshotJobName(cluster *openbaov1alpha1.OpenBaoCluster, attempt string) string {
	if cluster == nil {
		return ""
	}
	blueRevision := ""
	if cluster.Status.BlueGreen != nil {
		blueRevision = cluster.Status.BlueGreen.BlueRevision
	}

	payload := fmt.Sprintf("%s|pre-upgrade-snapshot|%s|%s|%s|%d|%s",
		cluster.Name,
		cluster.Status.CurrentVersion,
		cluster.Spec.Version,
		cluster.Spec.Image,
		cluster.Spec.Replicas,
		blueRevision,
	)
	if attempt != "" {
		payload += "|" + attempt
	}
	sum := sha256.Sum256([]byte(payload))
	suffix := hex.EncodeToString(sum[:])[:10]

	base := fmt.Sprintf("%s%s-preupgrade-snapshot", jobNamePrefix, cluster.Name)
	base = strings.ToLower(base)
	base = strings.ReplaceAll(base, "_", "-")

	maxBaseLen := 63 - 1 - len(suffix) // "-" + suffix
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
		base = strings.TrimRight(base, "-")
	}

	return fmt.Sprintf("%s-%s", base, suffix)
}
