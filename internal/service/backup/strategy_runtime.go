package backup

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

// UpgradeStrategyRuntime implements pre-upgrade backup operations for upgrade strategies.
type UpgradeStrategyRuntime struct {
	client client.Client
	reader client.Reader
	scheme *runtime.Scheme
}

// NewUpgradeStrategyRuntime creates a runtime adapter for strategy packages.
func NewUpgradeStrategyRuntime(c client.Client, scheme *runtime.Scheme) *UpgradeStrategyRuntime {
	return &UpgradeStrategyRuntime{
		client: c,
		reader: c,
		scheme: scheme,
	}
}

// WithReader uses a live reader for the final storage credential check.
func (r *UpgradeStrategyRuntime) WithReader(reader client.Reader) *UpgradeStrategyRuntime {
	if reader != nil {
		r.reader = reader
	}
	return r
}

// EnsureServiceAccount creates or updates the ServiceAccount used by backup jobs.
func (r *UpgradeStrategyRuntime) EnsureServiceAccount(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return EnsureBackupServiceAccount(ctx, r.client, r.scheme, cluster)
}

// EnsureRBAC creates or updates Role/RoleBinding required by backup jobs.
func (r *UpgradeStrategyRuntime) EnsureRBAC(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	return EnsureBackupRBAC(ctx, r.client, r.scheme, cluster)
}

// BuildPreUpgradeJob constructs a pre-upgrade snapshot backup job.
func (r *UpgradeStrategyRuntime) BuildPreUpgradeJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, opts portbackup.JobBuildOptions) (*batchv1.Job, error) {
	return buildPreparedJob(ctx, r.reader, cluster, JobOptions{
		JobName:                opts.JobName,
		JobType:                JobTypePreUpgrade,
		FilenamePrefix:         opts.FilenamePrefix,
		VerifiedExecutorDigest: opts.VerifiedExecutorDigest,
		ClientConfig:           opts.ClientConfig,
		Platform:               opts.Platform,
		TargetStatefulSetName:  opts.TargetStatefulSetName,
	})
}

// Use the last Secret read to build the Job. Image verification and a backup
// reservation can outlive an earlier readiness check.
func buildPreparedJob(ctx context.Context, reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster, opts JobOptions,
) (*batchv1.Job, error) {
	if backup := cluster.Spec.Backup; backup != nil && cluster.Spec.Profile == openbaov1alpha1.ProfileHardened &&
		backup.Target.Provider == constants.StorageProviderAzure {
		ready, err := workloadidentity.EvaluateAzureStorage(ctx, reader, cluster.Namespace, backup.Target, false)
		if err != nil {
			return nil, fmt.Errorf("check Azure backup credentials: %w", err)
		}
		if ready.Status != metav1.ConditionTrue {
			return nil, newBackupWarningError(ready.Reason, ready.Message)
		}
		opts.AzureIdentity = ready.AzureIdentity
	}
	return BuildJob(cluster, opts)
}
