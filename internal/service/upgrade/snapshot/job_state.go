package snapshot

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	batchv1 "k8s.io/api/batch/v1"

	"github.com/kubebao/openbao-operator/internal/adapter/kube"
)

// ReadJob returns only Jobs managed by this cluster. A missing Job
// has no result. Transport errors and ownership conflicts block progress.
func ReadJob(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster, name string) (*batchv1.Job, error) {
	job, err := opslifecycle.ReadManagedJob(ctx, reader, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, cluster, api.GroupVersion.WithKind("OpenBaoCluster"), "observe pre-upgrade backup")
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get backup job %s: %w", name, err)
	}
	return job, nil
}

// JobState classifies the state of a pre-upgrade snapshot Job.
type JobState string

const (
	JobStateNone      JobState = ""
	JobStateRunning   JobState = "running"
	JobStateFailed    JobState = "failed"
	JobStateSucceeded JobState = "succeeded"
)

// JobStateFromBatchJob classifies a Kubernetes Job.
func JobStateFromBatchJob(job *batchv1.Job) JobState {
	if job == nil {
		return JobStateNone
	}
	// Pod counters can change while Kubernetes is retrying or terminating
	// an executor. Only a terminal Job condition settles the snapshot.
	switch kube.JobTerminalCondition(job) {
	case batchv1.JobComplete:
		return JobStateSucceeded
	case batchv1.JobFailed:
		return JobStateFailed
	case batchv1.JobSuspended, batchv1.JobFailureTarget, batchv1.JobSuccessCriteriaMet:
		// These conditions can precede a terminal condition.
	}
	return JobStateRunning
}
