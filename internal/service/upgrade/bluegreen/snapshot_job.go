package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	snapshothelpers "github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// Check the snapshot reservation before preparing its runtime and again
// immediately before creating a Job.
func (m *Manager) checkSnapshotExecution(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.PreUpgradeSnapshotJobName == "" {
		return fmt.Errorf("a pre-upgrade snapshot Job reservation is required")
	}
	if bg.Commitment != nil {
		return m.checkLiveExecution(ctx, cluster)
	}
	return nil
}

// Submit the reserved snapshot. Observe its outcome on the next pass,
// including when another reconciler created the Job first.
func (m *Manager) ensurePreUpgradeSnapshotJob(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	if err := snapshothelpers.ValidatePreUpgradeSnapshotPrerequisites(ctx, m.client, cluster, snapshothelpers.ValidationOptions{
		MissingBackupMessage:  "backup configuration required for pre-upgrade snapshot",
		RequireEndpoint:       true,
		RequireTokenSecret:    false,
		NetworkErrorMessage:   "hardened profile with pre-upgrade snapshots enabled requires explicit spec.network.egressRules so snapshot Jobs can reach the object storage endpoint",
		AuthenticationMessage: "backup authentication is required: set spec.backup.jwtAuthRole or spec.backup.tokenSecretRef (or enable spec.selfInit.oidc.enabled=true)",
	}); err != nil {
		return operatorerrors.WithReason(upgrade.ReasonPreUpgradeBackupFailed, operatorerrors.WrapPermanentConfig(err))
	}

	if err := m.checkSnapshotExecution(ctx, cluster); err != nil {
		return err
	}
	jobName := cluster.Status.BlueGreen.PreUpgradeSnapshotJobName
	if err := snapshothelpers.EnsureRuntime(ctx, m.backupRuntime, cluster); err != nil {
		return err
	}

	// A Job can appear while we prepare the backup runtime. On a create
	// collision the same ownership check must also reject a missing Job.
	reader := m.executionReader()
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: jobName}
	read := func(action string) error {
		_, err := opslifecycle.ReadManagedJob(ctx, reader, key, cluster,
			openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"), action)
		return err
	}
	err := read("observe blue-green upgrade")
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get Job %s: %w", key, err)
	}

	digest, err := snapshothelpers.ResolvePreUpgradeSnapshotExecutorDigest(
		ctx, logger, m.operatorImageVerifier, cluster, constants.ReasonBlueGreenSnapshotImageVerificationFailed,
		"Pre-upgrade snapshot executor image verification failed")
	if err != nil {
		return err
	}
	job, err := m.buildSnapshotJob(ctx, cluster, jobName, digest)
	if err != nil {
		return err
	}
	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, m.scheme); err != nil {
		return fmt.Errorf("failed to prepare Job ownership %s: %w", key, err)
	}
	if err := m.checkSnapshotExecution(ctx, cluster); err != nil {
		return err
	}
	logger.Info("Creating Job", "job", jobName, "component", ComponentUpgradeSnapshot, "phase", "pre-upgrade")
	if err := m.client.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create Job %s: %w", key, err)
		}
		if err := read("use existing blue-green upgrade"); err != nil {
			return fmt.Errorf("job create collided with an untrusted existing Job: %w", err)
		}
		logger.V(1).Info("Job already exists after create attempt; ownership verified", "job", jobName)
	}
	return nil
}

// buildSnapshotJob creates a backup Job spec for upgrade snapshots.
func (m *Manager) buildSnapshotJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, jobName, verifiedExecutorDigest string) (*batchv1.Job, error) {
	const phase = "pre-upgrade"
	job, err := m.backupRuntime.BuildPreUpgradeJob(ctx, cluster, portbackup.JobBuildOptions{
		JobName:                jobName,
		VerifiedExecutorDigest: verifiedExecutorDigest,
		FilenamePrefix:         phase,
		ClientConfig:           m.clientConfig,
		Platform:               m.Platform,
		TargetStatefulSetName:  portworkload.StableVoterStatefulSetName(cluster),
	})

	if err != nil {
		return nil, err
	}

	// Distinguish upgrade snapshots from scheduled backups.
	metav1.SetMetaDataLabel(&job.ObjectMeta, constants.LabelOpenBaoComponent, ComponentUpgradeSnapshot)
	delete(job.Labels, constants.LabelOpenBaoBackupType)
	metav1.SetMetaDataLabel(&job.Spec.Template.ObjectMeta, constants.LabelOpenBaoComponent, ComponentUpgradeSnapshot)
	delete(job.Spec.Template.Labels, constants.LabelOpenBaoBackupType)
	metav1.SetMetaDataAnnotation(&job.ObjectMeta, AnnotationSnapshotPhase, phase)
	return job, nil
}

func podSnapshotsFromPods(pods []corev1.Pod) ([]podSnapshot, error) {
	snapshots := make([]podSnapshot, 0, len(pods))
	for i := range pods {
		pod := &pods[i]

		sealed, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
		if err != nil {
			return nil, fmt.Errorf("failed to parse sealed label on pod %s: %w", pod.Name, err)
		}

		active := false
		isActive, isActivePresent, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if err == nil && isActivePresent && isActive {
			active = true
		}

		snapshots = append(snapshots, podSnapshot{
			Ready:    isPodReady(pod),
			Unsealed: present && !sealed,
			Active:   active,
			Deleting: pod.DeletionTimestamp != nil,
		})
	}
	return snapshots, nil
}
