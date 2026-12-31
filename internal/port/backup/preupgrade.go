package backup

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// JobTTLSeconds sets the cleanup deadline one hour after the backup Job finishes.
const JobTTLSeconds = 3600

// JobBuildOptions identifies one pre-upgrade snapshot. The backup manager supplies the executor settings.
type JobBuildOptions struct {
	JobName                string
	FilenamePrefix         string
	VerifiedExecutorDigest string
	TargetStatefulSetName  string
}

// PreUpgradeSnapshotRuntime supplies backup resources to the rolling upgrade manager.
type PreUpgradeSnapshotRuntime interface {
	EnsureServiceAccount(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error
	EnsureRBAC(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error
	BuildPreUpgradeJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, opts JobBuildOptions) (*batchv1.Job, error)
}
