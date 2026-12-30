package upgrade

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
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

// JobResult contains the status of an upgrade executor Job.
// This is used by both rolling upgrades and blue/green upgrades.
type JobResult struct {
	UID       types.UID
	Name      string
	Exists    bool
	Succeeded bool
	Failed    bool
	Running   bool
}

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
	action ExecutorAction, runID, blueRevision, greenRevision string, beforeCreate func(context.Context) error,
) (*JobResult, error) {
	if cluster == nil {
		return nil, fmt.Errorf("cluster is required")
	}
	if err := checkExecutorRun(cluster, action, runID); err != nil {
		return nil, err
	}
	if jobs.Reader == nil {
		jobs.Reader = jobs.Client
	}
	key := types.NamespacedName{Namespace: cluster.Namespace, Name: ExecutorJobName(cluster.Name, action, runID, blueRevision, greenRevision)}
	read := func() (*batchv1.Job, error) {
		return opslifecycle.ReadManagedJob(ctx, jobs.Reader, key, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), "observe upgrade")
	}
	job, err := read()
	if err == nil {
		return observedExecutorResult(cluster, job, action, runID)
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get upgrade Job %s: %w", key, err)
	}
	if beforeCreate == nil {
		return nil, fmt.Errorf("missing authorization check for upgrade Job %s", key)
	}
	image, err := resolveUpgradeExecutorImage(cluster, "")
	if err != nil {
		return nil, fmt.Errorf("resolve upgrade executor image: %w", err)
	}
	digest, err := VerifyOperatorImageDigest(ctx, logger, jobs.Verifier, cluster, image, "", "upgrade executor image verification failed")
	if err != nil {
		return nil, err
	}
	job, err = buildUpgradeExecutorJob(cluster, key.Name, action, runID, blueRevision, greenRevision, digest, jobs.ClientConfig, jobs.Platform)
	if err != nil {
		return nil, fmt.Errorf("build upgrade Job %s: %w", key, err)
	}
	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, jobs.Scheme); err != nil {
		return nil, fmt.Errorf("prepare upgrade Job ownership %s: %w", key, err)
	}
	if err := beforeCreate(ctx); err != nil {
		return nil, fmt.Errorf("authorize upgrade Job %s: %w", key, err)
	}
	logger.Info("Creating upgrade executor Job", "job", key, "action", action, "runID", runID)
	err = jobs.Client.Create(ctx, job)
	if err == nil {
		return executorResultFromJob(job), nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create upgrade Job %s: %w", key, err)
	}
	job, err = read()
	if err != nil {
		return nil, fmt.Errorf("upgrade Job create collided with an untrusted existing Job: %w", err)
	}
	return observedExecutorResult(cluster, job, action, runID)
}

func checkExecutorRun(c *openbaov1alpha1.OpenBaoCluster, action ExecutorAction, runID string) error {
	bg := c.Status.BlueGreen
	if action == ExecutorActionRollingStepDownLeader || bg == nil {
		return nil
	}
	if bg.Commitment == nil && !strings.HasPrefix(bg.OperationID, BlueGreenCommitmentPrefix) {
		return nil
	}
	if bg.Commitment == nil || !strings.HasPrefix(bg.OperationID, BlueGreenCommitmentPrefix) || !strings.HasPrefix(runID, bg.OperationID+"/") {
		return fmt.Errorf("executor %s does not match the recorded BlueGreen attempt", action)
	}
	return nil
}

func observedExecutorResult(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job, action ExecutorAction, runID string) (*JobResult, error) {
	if action == ExecutorActionRollingStepDownLeader {
		if err := ValidateRollingStepDownJob(cluster, job, runID); err != nil {
			return nil, err
		}
	} else if bg := cluster.Status.BlueGreen; bg != nil && (bg.Commitment != nil || strings.HasPrefix(bg.OperationID, BlueGreenCommitmentPrefix)) {
		if err := checkExecutorRun(cluster, action, runID); err != nil {
			return nil, err
		}
		if !sameExecutorAttempt(job, action, runID) {
			return nil, fmt.Errorf("upgrade Job %s does not match the recorded BlueGreen attempt", job.Name)
		}
	}
	result := executorResultFromJob(job)
	if action == ExecutorActionBlueGreenRemoveGreenPeers && result.Succeeded && !removedGreenMembership(cluster, job, runID) {
		return nil, fmt.Errorf("peer removal Job %s cannot confirm the recorded Green membership", job.Name)
	}
	return result, nil
}

func sameExecutorAttempt(job *batchv1.Job, action ExecutorAction, runID string) bool {
	return runID != "" && job.Annotations["openbao.org/upgrade-run-id"] == runID && job.Annotations["openbao.org/upgrade-action"] == string(action)
}

// Previous operators could start removal with the requested replica count.
// The Job name includes the revisions and attempt but omits the count.
func removedGreenMembership(cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job, runID string) bool {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.GreenReplicas < 1 || bg.GreenRevision == "" ||
		!sameExecutorAttempt(job, ExecutorActionBlueGreenRemoveGreenPeers, runID) {
		return false
	}
	for _, container := range job.Spec.Template.Spec.Containers {
		if container.Name != "upgrade-executor" {
			continue
		}
		env := make(map[string]string, len(container.Env))
		for _, v := range container.Env {
			env[v.Name] = v.Value
		}
		return env[constants.EnvUpgradeAction] == string(ExecutorActionBlueGreenRemoveGreenPeers) &&
			env[constants.EnvUpgradeGreenRevision] == bg.GreenRevision &&
			env[constants.EnvClusterReplicas] == fmt.Sprint(bg.GreenReplicas)
	}
	return false
}

func executorResultFromJob(job *batchv1.Job) *JobResult {
	outcome := kube.JobTerminalCondition(job)
	return &JobResult{Exists: true,
		Name:      job.Name,
		UID:       job.UID,
		Succeeded: outcome == batchv1.JobComplete,
		Failed:    outcome == batchv1.JobFailed,
		Running:   outcome != batchv1.JobComplete && outcome != batchv1.JobFailed,
	}
}
