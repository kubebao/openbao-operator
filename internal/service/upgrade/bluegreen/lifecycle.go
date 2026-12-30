package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

func (m *Manager) recordBlueGreenUpgradeStart(logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.OperationID != "" {
		return
	}
	logger.Info("Starting blue/green upgrade",
		"fromVersion", cluster.Status.CurrentVersion,
		"targetVersion", cluster.Spec.Version)
	m.emitNormalEvent(cluster, ReasonUpgradeStarted, "Blue/green upgrade started from %s to %s", cluster.Status.CurrentVersion, cluster.Spec.Version)
	logging.LogAuditEvent(logger, logging.EventUpgradeStarted, upgrade.UpgradeStartedAuditFields(
		cluster,
		string(openbaov1alpha1.UpdateStrategyBlueGreen),
		cluster.Status.CurrentVersion,
		cluster.Spec.Version,
	))

	core.InitializeBlueGreenManualPromotion(bg, cluster.Spec.Upgrade)
	// An idle status retains the last Job as history until the next admission.
	bg.PreUpgradeSnapshotJobName = ""
	bg.OperationID = upgrade.BlueGreenCommitmentPrefix + string(uuid.NewUUID())
}

func blueGreenPreUpgradeSnapshotEnabled(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	u := cluster.Spec.Upgrade
	return u != nil && (u.PreUpgradeSnapshot || u.BlueGreen != nil && u.BlueGreen.PreUpgradeSnapshot)
}

func requiresSnapshot(c *openbaov1alpha1.OpenBaoCluster) bool {
	commit := c.Status.BlueGreen.Commitment
	return commit != nil && commit.SnapshotRequired || blueGreenPreUpgradeSnapshotEnabled(c)
}

// Reserve the operation and its exact Job name in one status write. A
// replacement leader can observe the Job even after the snapshot setting
// changes. A second attempt at the same target uses a different name.
func (m *Manager) ensureBlueGreenPreUpgradeSnapshotComplete(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, bool, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return phaseOutcome{}, true, fmt.Errorf("blue/green status is nil")
	}
	wait := requeueAfterOutcome(constants.RequeueShort)
	if bg.PreUpgradeSnapshotJobName == "" {
		if !requiresSnapshot(cluster) {
			return phaseOutcome{}, false, nil
		}
		bg.PreUpgradeSnapshotJobName = preUpgradeSnapshotJobName(cluster)
		return wait, true, nil
	}
	jobName := bg.PreUpgradeSnapshotJobName
	job, err := m.observeSnapshot(ctx, cluster)
	if err != nil {
		return phaseOutcome{}, true, err
	}

	terminal := kube.JobTerminalCondition(job)
	if job != nil && terminal == "" {
		return wait, true, nil
	}

	// Before this checkpoint existed, the Job name included the target
	// but no attempt ID. Honor only the exact name recorded by that owner.
	legacy := jobName == snapshotJobName(cluster, "")
	if !legacy && jobName != preUpgradeSnapshotJobName(cluster) {
		// The target changed while the snapshot was pending. Retire this
		// attempt before admitting the next one.
		return wait, true, m.abandonIdleUpgrade(ctx, logger, cluster)
	}
	switch {
	case terminal == batchv1.JobFailed:
		m.emitWarningEvent(cluster, upgrade.ReasonPreUpgradeSnapshotFailed, "Pre-upgrade snapshot Job %s failed", jobName)
		return phaseOutcome{}, true, fmt.Errorf("pre-upgrade snapshot job failed: %s", jobName)
	case terminal == batchv1.JobComplete:
		m.emitNormalEvent(cluster, upgrade.ReasonPreUpgradeSnapshotCompleted, "Pre-upgrade snapshot completed successfully with Job %s", jobName)
		return phaseOutcome{}, false, nil
	case job == nil:
		if legacy {
			// Older operators recorded the name only after creation. Its
			// disappearance does not establish that the snapshot succeeded.
			return phaseOutcome{}, true, fmt.Errorf("cannot verify the previous pre-upgrade snapshot Job %s", jobName)
		}
		if err := m.ensurePreUpgradeSnapshotJob(ctx, logger, cluster); err != nil {
			return phaseOutcome{}, true, err
		}
		m.emitNormalEvent(cluster, upgrade.ReasonPreUpgradeSnapshotJobCreated, "Created pre-upgrade snapshot Job %s", jobName)
	}
	return wait, true, nil
}

// Release only the reservation that authorized this Idle attempt. A newer
// checkpoint or a snapshot that started during the read prevents release.
func (m *Manager) abandonIdleUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Status.BlueGreen == nil || cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseIdle {
		return fmt.Errorf("cannot abandon an upgrade outside the Idle phase")
	}
	check := func(live *openbaov1alpha1.OpenBaoCluster) error {
		if err := checkExecution(cluster, live); err != nil {
			return err
		}
		running, err := m.reservedSnapshotRunning(ctx, live)
		if err != nil {
			return err
		}
		if running {
			return fmt.Errorf("snapshot %s is still running", live.Status.BlueGreen.PreUpgradeSnapshotJobName)
		}
		return nil
	}
	if err := core.ReleaseUpgradeLockIfHeldWithReaderIf(ctx, m.reader, m.client, logger, cluster, check); err != nil {
		return err
	}
	core.ResetBlueGreenTransientState(cluster.Status.BlueGreen)
	return nil
}

// Idle retains the previous Job name as history after releasing its operation.
func (m *Manager) reservedSnapshotRunning(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.OperationID == "" || bg.PreUpgradeSnapshotJobName == "" {
		return false, nil
	}
	job, err := m.observeSnapshot(ctx, cluster)
	return job != nil && kube.JobTerminalCondition(job) == "", err
}

func (m *Manager) observeSnapshot(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*batchv1.Job, error) {
	job, err := snapshot.ReadJob(ctx, m.executionReader(), cluster, cluster.Status.BlueGreen.PreUpgradeSnapshotJobName)
	if err != nil {
		return nil, fmt.Errorf("failed to check pre-upgrade snapshot job status: %w", err)
	}
	return job, nil
}

func (m *Manager) finalizeUpgradeTerminalState(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	promoteGreenToBlue bool,
) error {
	// AdminOps also persists status on error. Keep the phase and its pinned
	// target intact if the release fails or its result is unknown.
	if err := core.ReleaseUpgradeLockIfHeldWithReader(ctx, m.reader, m.client, logger, cluster); err != nil {
		return err
	}
	core.FinalizeBlueGreenTerminalState(cluster.Status.BlueGreen, promoteGreenToBlue)
	return nil
}

func (m *Manager) completeBlueGreenUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (phaseOutcome, error) {
	if portworkload.DesiredReaders(cluster.Spec.ReadReplicas) > 0 {
		beginSteadyReadReplicaRestore(logger, cluster.Status.BlueGreen)
		return advance(openbaov1alpha1.PhaseRestoringReadReplicas), nil
	}

	return m.finalizeCompletedBlueGreenUpgrade(ctx, logger, cluster, true)
}

func (m *Manager) finalizeCompletedBlueGreenUpgrade(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	promoteGreenToBlue bool,
) (phaseOutcome, error) {
	completedVersion, err := m.promotedVersion(ctx, cluster)
	if err != nil {
		return phaseOutcome{}, fmt.Errorf("recover promoted OpenBao version: %w", err)
	}
	if completedVersion == "" {
		logger.Info("Waiting for the promoted voters to report their OpenBao version")
		return requeueAfterOutcome(constants.RequeueShort), nil
	}
	if err := m.finalizeUpgradeTerminalState(ctx, logger, cluster, promoteGreenToBlue); err != nil {
		logger.Error(err, "Failed to finalize blue/green terminal state")
		return phaseOutcome{}, err
	}

	// The requested version may already have changed. Leave the promoted
	// version for Status on both the direct and the read-replica cleanup paths.
	if completedVersion != cluster.Status.CurrentVersion {
		cluster.Status.BlueGreen.GreenVersion = completedVersion
	}
	logger.Info("Blue/green upgrade completed", "newVersion", completedVersion)
	logging.LogAuditEvent(logger, logging.EventUpgradeCompleted, upgrade.UpgradeCompletedAuditFields(
		cluster,
		string(openbaov1alpha1.UpdateStrategyBlueGreen),
		completedVersion,
	))
	m.emitNormalEvent(cluster, ReasonUpgradeComplete, "Blue/green upgrade completed for target version %s", completedVersion)

	outcome := requeueAfterOutcome(constants.RequeueShort)
	outcome.observation.Outcome = openbaov1alpha1.UpgradeSucceeded
	return outcome, nil
}

func (m *Manager) completeBlueGreenRollback(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	rollbackReason string,
) (phaseOutcome, error) {
	if err := m.finalizeUpgradeTerminalState(ctx, logger, cluster, false); err != nil {
		return phaseOutcome{}, err
	}

	logger.Info("Blue/green rollback completed", "reason", rollbackReason)
	logging.LogAuditEvent(logger, logging.EventRollbackCompleted, map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"reason":            rollbackReason,
	})

	outcome := done()
	outcome.observation.Outcome = openbaov1alpha1.UpgradeRolledBack
	return outcome, nil
}
