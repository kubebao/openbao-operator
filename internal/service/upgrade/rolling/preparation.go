package rolling

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// The lock serializes changes. The preparation identifies which change and
// which recovery point may pass the publication barrier across restarts.
func (m *Manager) acceptPreparation(ctx context.Context, c *api.OpenBaoCluster) error {
	p := c.Status.RollingPreparation()
	candidate := m.candidate
	if candidate == nil || candidate.Voters == nil || candidate.Voters.UID == "" || candidate.TargetHash == "" {
		return fmt.Errorf("a verified rolling target and voter pool are required")
	}
	if p == nil {
		p = &api.RollingPreparation{
			Attempt: string(uuid.NewUUID()), FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version,
			PoolUID: string(candidate.Voters.UID), TargetHash: candidate.TargetHash,
		}
	} else {
		if p.Attempt == "" || !matchesPreparation(p, c, candidate) {
			return rollingAttemptChanged()
		}
		p = p.DeepCopy()
		if p.TargetHash != candidate.TargetHash && p.SnapshotJob == "" {
			p.Attempt = string(uuid.NewUUID())
			p.TargetHash = candidate.TargetHash
		}
	}
	return m.reservePreparation(ctx, c, p)
}

// Before execution IDs, some checkpoints contained only a start time or
// the version pair. Scope the latter to this cluster and transition. The
// reservation separately binds the voter pool and the observed Job UID.
func snapshotAttempt(c *api.OpenBaoCluster) string {
	progress := c.Status.Upgrade
	if progress.ExecutionID != "" {
		return progress.ExecutionID
	}
	if progress.StartedAt != nil {
		return "started-" + progress.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	return "legacy-" + snapshotTransition(c, progress)
}

func snapshotBelongsTo(p *api.RollingPreparation, c *api.OpenBaoCluster) bool {
	progress := c.Status.Upgrade
	return p.Attempt == snapshotAttempt(c) && p.FromVersion == progress.FromVersion && p.TargetVersion == progress.TargetVersion
}

// A snapshot requested after publication still belongs to the accepted
// execution. A change to the request cannot let the first voter skip it.
func (m *Manager) acceptLateSnapshot(ctx context.Context, c *api.OpenBaoCluster) error {
	progress := c.Status.Upgrade
	if p := c.Status.RollingPreparation(); p != nil {
		if !snapshotBelongsTo(p, c) || p.SnapshotJob == "" {
			return rollingAttemptChanged()
		}
		return nil
	}
	if progress.PreUpgradeSnapshotJobName != "" {
		return nil
	}
	if c.Spec.Upgrade == nil || !c.Spec.Upgrade.PreUpgradeSnapshot {
		if progress.Failure != nil {
			return m.checkSnapshotWorkers(ctx, c, "")
		}
		return nil
	}
	sts, err := m.snapshotSource(ctx, c)
	if err != nil || sts == nil {
		return err
	}
	target, err := portworkload.RollingTarget(sts)
	if err != nil {
		return err
	}
	return m.reservePreparation(ctx, c, &api.RollingPreparation{
		Attempt: snapshotAttempt(c), FromVersion: progress.FromVersion, TargetVersion: progress.TargetVersion,
		PoolUID: string(sts.UID), TargetHash: target,
	})
}

// Only a failed rollout can stage a correction after publication. Require
// the same voter pool and proof that no voter has been released.
func (m *Manager) snapshotTarget(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) (string, error) {
	progress := c.Status.Upgrade
	if progress == nil {
		if next := m.candidate; next != nil && next.TargetHash != "" {
			return next.TargetHash, nil
		}
		return p.TargetHash, nil
	}
	if !snapshotBelongsTo(p, c) {
		return "", rollingAttemptChanged()
	}
	sts, err := m.snapshotSource(ctx, c)
	if err != nil {
		return "", err
	}
	if sts == nil || string(sts.UID) != p.PoolUID {
		return "", rollingAttemptChanged()
	}
	target, err := portworkload.RollingTarget(sts)
	if err == nil && target != p.TargetHash && progress.Failure == nil {
		return "", rollingAttemptChanged()
	}
	return target, err
}

func (m *Manager) reservePreparation(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) error {
	if p.SnapshotJob == "" && c.Spec.Upgrade != nil && c.Spec.Upgrade.PreUpgradeSnapshot {
		job, name, err := m.selectSnapshotJob(ctx, c)
		if err != nil {
			return err
		}
		p.SnapshotJob = name
		p.SnapshotRetry = upgrade.Requests(c).Retry
		p.SnapshotPolicy, err = recoveryPolicy(c.Spec.Backup)
		if err != nil {
			return err
		}
		if job != nil {
			p.SnapshotUID = string(job.UID)
		}
	}
	if old := c.Status.RollingPreparation(); old == nil || old.SnapshotJob == "" && p.SnapshotJob != "" {
		if err := m.checkSnapshotWorkers(ctx, c, p.SnapshotJob); err != nil {
			return err
		}
	}
	return m.savePreparation(ctx, c, p)
}

// Periodic scheduling, restore tests and retention do not change the
// recovery point. A different destination or executor requires a new Job.
func recoveryPolicy(backup *api.BackupSchedule) (string, error) {
	if backup == nil {
		return "", nil
	}
	inputs := *backup
	inputs.Schedule, inputs.Retention, inputs.RestoreTest = "", nil, nil
	b, err := json.Marshal(inputs)
	if err != nil {
		return "", fmt.Errorf("identify pre-upgrade backup inputs: %w", err)
	}
	return fmt.Sprintf("v1:%x", sha256.Sum256(b)), nil
}

func matchesPreparation(p *api.RollingPreparation, c *api.OpenBaoCluster, candidate *portworkload.UpgradeCandidate) bool {
	return p.FromVersion == c.Status.CurrentVersion && p.TargetVersion == c.Spec.Version && p.PoolUID == string(candidate.Voters.UID)
}

func (m *Manager) savePreparation(ctx context.Context, c *api.OpenBaoCluster, next *api.RollingPreparation) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	if !ptr.Equal(c.Status.RollingPreparation(), next) {
		if err := m.commitProgress(ctx, c, func(live *api.OpenBaoCluster) error {
			if err := confirmRollingStart(c, live); err != nil {
				return err
			}
			if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) {
				return rollingAttemptChanged()
			}
			live.Status.SetRollingPreparation(next)
			return nil
		}, adminops.PatchRollingCheckpoint); err != nil {
			return fmt.Errorf("record rolling preparation: %w", err)
		}
	}
	if !ptr.Equal(c.Status.RollingPreparation(), next) {
		return fmt.Errorf("rolling preparation was not persisted")
	}
	_, err := m.readRollingStart(ctx, c)
	return err
}

// Once a Job has been seen, a new object with the same name cannot stand
// in for it. After success, Job retention is independent of the upgrade.
func (m *Manager) preparedSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) (*batchv1.Job, string, error) {
	job, err := snapshot.ReadJob(ctx, m.jobReader(), c, p.SnapshotJob)
	if err != nil {
		return nil, "", err
	}
	if p.SnapshotUID != "" && (job == nil || p.SnapshotUID != string(job.UID)) {
		return nil, "", fmt.Errorf("pre-upgrade snapshot Job %s is missing or replaced", p.SnapshotJob)
	}
	if job != nil && job.UID == "" {
		return nil, "", fmt.Errorf("pre-upgrade snapshot Job %s has no identity", p.SnapshotJob)
	}
	return job, p.SnapshotJob, nil
}

// keepPreparedSnapshot preserves an accepted requirement until a qualified
// replacement is available. The old Job can finish after a cancellation.
func (m *Manager) keepPreparedSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) (bool, error) {
	if !validSnapshotReceipt(c, &api.UpgradeProgress{FromVersion: p.FromVersion, TargetVersion: p.TargetVersion, PreUpgradeSnapshotJobName: p.SnapshotJob}) {
		return false, fmt.Errorf("invalid prepared snapshot Job name %q", p.SnapshotJob)
	}
	policy, err := recoveryPolicy(c.Spec.Backup)
	if err != nil {
		return false, err
	}
	target, err := m.snapshotTarget(ctx, c, p)
	if err != nil {
		return false, err
	}
	if !p.SnapshotStopping && target == p.TargetHash && (policy == "" || policy == p.SnapshotPolicy) {
		return true, nil
	}
	if !p.SnapshotComplete {
		pending, err := m.stopPreparedSnapshot(ctx, c, p)
		if err != nil || pending {
			return false, err
		}
	}
	return true, m.replaceSnapshot(ctx, c, p, target, policy)
}

func (m *Manager) replaceSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation, target, policy string) error {
	next := *p
	if target != p.TargetHash && c.Status.Upgrade == nil {
		next.Attempt = string(uuid.NewUUID())
	}
	next.TargetHash = target
	next.SnapshotRetry = upgrade.Requests(c).Retry
	next.SnapshotJob, next.SnapshotPolicy = m.replacementSnapshotName(c, p.SnapshotJob), policy
	next.SnapshotUID, next.SnapshotComplete, next.SnapshotStopping = "", false, false
	return m.savePreparation(ctx, c, &next)
}

func (m *Manager) stopPreparedSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) (bool, error) {
	job, _, err := m.preparedSnapshot(ctx, c, p)
	if err != nil || snapshot.JobStateFromBatchJob(job) != snapshot.JobStateRunning {
		return false, err
	}
	next := *p
	next.SnapshotStopping = true
	next.SnapshotUID = string(job.UID)
	if err := m.savePreparation(ctx, c, &next); err != nil {
		return false, err
	}
	return true, m.setSnapshotCleanup(ctx, job, drainReservedSnapshot)
}

func (m *Manager) saveSnapshotObservation(ctx context.Context, c *api.OpenBaoCluster, job *batchv1.Job, complete bool) error {
	p := c.Status.RollingPreparation()
	if p == nil {
		return nil
	}
	if p.SnapshotStopping || p.SnapshotJob != job.Name || job.UID == "" || p.SnapshotUID != "" && p.SnapshotUID != string(job.UID) {
		return rollingAttemptChanged()
	}
	next := *p
	next.SnapshotUID = string(job.UID)
	next.SnapshotComplete = complete
	// A retry received while the worker is running cannot be reused if
	// that worker later fails. Removing the request cannot reset it.
	if retry := upgrade.Requests(c).Retry; retry != "" {
		next.SnapshotRetry = retry
	}
	return m.savePreparation(ctx, c, &next)
}

func (m *Manager) superseded(c *api.OpenBaoCluster, p *api.RollingPreparation) bool {
	if p.TargetVersion != c.Spec.Version {
		return true
	}
	next := m.candidate
	if next == nil {
		return false
	}
	return next.Serving && p.FromVersion == c.Spec.Version
}

// Withdraw only before any activation. A separate pass must reassess the
// serving workload before it accepts another target or starts a backup.
func (m *Manager) withdrawPreparation(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, p *api.RollingPreparation) error {
	if !core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock) {
		_, err := core.AcquireUpgradeLockWithReaderIf(ctx, m.reader, m.client, logger, c, "settle upgrade preparation", func(live *api.OpenBaoCluster) error { return confirmRollingStart(c, live) })
		return err
	}
	if p.SnapshotJob != "" && !p.SnapshotComplete {
		pending, err := m.stopPreparedSnapshot(ctx, c, p)
		if err != nil || pending {
			return err
		}
	}
	sts, n, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return err
	}
	if c.Status.CurrentVersion != p.FromVersion || string(sts.UID) != p.PoolUID || sts.DeletionTimestamp != nil ||
		!resourceownership.HasExactControllerOwnerReference(sts, c, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return rollingAttemptChanged()
	}
	s := sts.Status
	if s.ObservedGeneration < sts.Generation || s.ReadyReplicas != n || s.CurrentRevision == "" || s.UpdateRevision == "" {
		return nil
	}
	if s.CurrentRevision != s.UpdateRevision && (portworkload.VoterPartition(sts) != n || s.UpdatedReplicas != 0 || s.CurrentReplicas != n) {
		return nil
	}
	if err := m.savePreparation(ctx, c, nil); err != nil {
		return err
	}
	return m.releaseIdleUpgradeLock(ctx, logger, c)
}
