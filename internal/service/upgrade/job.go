package upgrade

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const (
	upgradeJobNamePrefix = "upgrade-"
	upgradeJobTTLSeconds = 3600 // 1 hour TTL for completed/failed jobs

	upgradeTokenVolumeName       = "openbao-token"
	upgradeTokenMountPath        = "/var/run/secrets/tokens" // #nosec G101 -- This is a mount path constant, not a credential
	upgradeTokenFileRelativePath = "openbao-token"
	upgradeTLSCAVolumeName       = "tls-ca"
)

// ExecutorJobs observes the published execution before creating a new Job.
type ExecutorJobs struct {
	Client       client.Client
	Reader       client.Reader
	Scheme       *runtime.Scheme
	ClientConfig portopenbao.ClientConfig
	Verifier     imageverify.Verifier
	Platform     string
}

// Ensure observes the exact attempt even when a new one cannot start.
// Recheck authorization after resolving the image, just before Create.
func (jobs ExecutorJobs) Ensure(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	runID string, beforeCreate func(context.Context) error,
) (*batchv1.Job, error) {
	if cluster == nil || strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("cluster and rolling step-down run ID are required")
	}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: ExecutorJobName(cluster, runID)}
	job, err := jobs.read(ctx, cluster, key, runID)
	if err == nil {
		return job, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get upgrade Job %s: %w", key, err)
	}
	if beforeCreate == nil {
		return nil, fmt.Errorf("missing authorization check for upgrade Job %s", key)
	}
	job, err = jobs.build(ctx, logger, cluster, key.Name, runID)
	if err != nil {
		return nil, fmt.Errorf("build upgrade Job %s: %w", key, err)
	}
	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, jobs.Scheme); err != nil {
		return nil, fmt.Errorf("prepare upgrade Job ownership %s: %w", key, err)
	}
	if err := beforeCreate(ctx); err != nil {
		return nil, fmt.Errorf("authorize upgrade Job %s: %w", key, err)
	}
	err = jobs.Client.Create(ctx, job)
	if err == nil {
		logger.Info("Created rolling step-down Job", "job", key, "runID", runID)
		return job, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create upgrade Job %s: %w", key, err)
	}
	job, err = jobs.read(ctx, cluster, key, runID)
	if err != nil {
		return nil, fmt.Errorf("upgrade Job create collided with an untrusted existing Job: %w", err)
	}
	return job, nil
}

// Both a late receipt and a create collision require independent ownership and attempt checks.
func (jobs ExecutorJobs) read(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, key client.ObjectKey, runID string,
) (*batchv1.Job, error) {
	if jobs.Reader == nil {
		jobs.Reader = jobs.Client
	}
	job, err := opslifecycle.ReadManagedJob(ctx, jobs.Reader, key, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "observe upgrade")
	if err != nil {
		return nil, err
	}
	if err := ValidateRollingStepDownJob(cluster, job, runID); err != nil {
		return nil, err
	}
	return job, nil
}
