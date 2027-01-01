package rolling

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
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
	if candidate == nil || candidate.Voters == nil || candidate.Voters.UID == "" || candidate.TargetHash == "" || candidate.TransitionHash == "" {
		return fmt.Errorf("a verified rolling target and voter pool are required")
	}
	if p == nil {
		p = &api.RollingPreparation{
			Attempt: string(uuid.NewUUID()), FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version,
			PoolUID: string(candidate.Voters.UID), TargetHash: candidate.TransitionHash,
		}
	} else {
		if p.Attempt == "" || !matchesPreparation(p, c, candidate) {
			return rollingAttemptChanged()
		}
		p = p.DeepCopy()
		// Preparation grants no publication rights. If the recovery
		// inputs change, replace the reservation before authorizing.
		if p.SnapshotJob == "" && p.TargetHash != candidate.TransitionHash {
			p.Attempt = string(uuid.NewUUID())
			p.TargetHash = candidate.TransitionHash
		}
	}
	return m.reservePreparation(ctx, c, p)
}

// A timed-out apply may still commit after a read of the serving template.
// Advance the resource version on that same object before replacing the
// proposal. A crash between this patch and the status write leaves the old
// proposal fenced. Another pass can finish the status write.
func (m *Manager) refreshProposal(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingUpgradeInputs, target string) error {
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return err
	}
	actual, err := portworkload.RollingTarget(sts)
	if err != nil {
		return err
	}
	if string(sts.UID) != p.VoterUID || actual != p.VoterSource && actual != p.VoterTarget {
		return rollingAttemptChanged()
	}
	if target == p.VoterTarget && p.VoterFence == sts.Annotations[constants.AnnotationPublicationFence] {
		return nil
	}
	if actual != p.VoterSource || actual == p.VoterTarget {
		return fmt.Errorf("%w: the accepted voter template is already published", errRolloutRetry)
	}
	if p.VoterFence == sts.Annotations[constants.AnnotationPublicationFence] {
		updated := sts.DeepCopy()
		metav1.SetMetaDataAnnotation(&updated.ObjectMeta, constants.AnnotationPublicationFence, string(uuid.NewUUID()))
		if err := resourceapply.PatchVoterRollout(ctx, m.client, sts, updated); err != nil {
			return fmt.Errorf("invalidate outstanding voter publication: %w", err)
		}
		sts = updated
	}
	p.VoterTarget, p.VoterFence = target, sts.Annotations[constants.AnnotationPublicationFence]
	return nil
}

func (m *Manager) reservePreparation(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) error {
	if p.SnapshotJob == "" && c.Spec.Upgrade != nil && c.Spec.Upgrade.PreUpgradeSnapshot {
		job, name, err := m.selectSnapshotJob(ctx, c)
		if err != nil {
			return err
		}
		p.SnapshotJob = name
		p.SnapshotRetry = upgrade.RetryRequest(c)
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
		}); err != nil {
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
func (m *Manager) preparedSnapshot(
	ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation,
) (*batchv1.Job, error) {
	if p == nil || p.SnapshotJob == "" {
		return nil, rollingAttemptChanged()
	}
	job, err := snapshot.ReadJob(ctx, m.jobReader(), c, p.SnapshotJob)
	if err != nil {
		return nil, err
	}
	if p.SnapshotUID != "" && (job == nil || p.SnapshotUID != string(job.UID)) {
		return nil, fmt.Errorf("pre-upgrade snapshot Job %s is missing or replaced", p.SnapshotJob)
	}
	if job != nil && job.UID == "" {
		return nil, fmt.Errorf("pre-upgrade snapshot Job %s has no identity", p.SnapshotJob)
	}
	return job, nil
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
	target := p.TargetHash
	if n := m.candidate; n != nil && n.TransitionHash != "" {
		target = n.TransitionHash
	}
	if !p.SnapshotStopping && target == p.TargetHash && (policy == "" || policy == p.SnapshotPolicy) {
		return true, nil
	}
	if pending, err := m.stopPreparedSnapshot(ctx, c, p); err != nil || pending {
		return false, err
	}
	return true, m.replaceSnapshot(ctx, c, p, target, policy)
}

func (m *Manager) replaceSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation, target, policy string) error {
	next := *p
	if target != p.TargetHash && c.Status.Upgrade == nil {
		next.Attempt = string(uuid.NewUUID())
	}
	next.TargetHash = target
	next.SnapshotRetry = upgrade.RetryRequest(c)
	next.SnapshotJob, next.SnapshotPolicy = m.replacementSnapshotName(c, p.SnapshotJob), policy
	next.SnapshotUID, next.SnapshotComplete, next.SnapshotStopping = "", false, false
	return m.savePreparation(ctx, c, &next)
}

func (m *Manager) stopPreparedSnapshot(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation) (bool, error) {
	if p.SnapshotJob == "" || p.SnapshotComplete {
		return false, nil
	}
	job, err := m.preparedSnapshot(ctx, c, p)
	if err != nil || job == nil || kube.JobTerminalCondition(job) != "" {
		return false, err
	}
	if err := m.markSnapshotStopping(ctx, c, p, job); err != nil {
		return false, err
	}
	return true, m.setSnapshotCleanup(ctx, job, drainReservedSnapshot)
}

func (m *Manager) markSnapshotStopping(ctx context.Context, c *api.OpenBaoCluster, p *api.RollingPreparation, job *batchv1.Job) error {
	next := *p
	next.SnapshotStopping = true
	next.SnapshotUID = string(job.UID)
	return m.savePreparation(ctx, c, &next)
}

// The caller created the Job or read it with preparedSnapshot, which rejects
// a different Job of the same name.
func (m *Manager) saveSnapshotObservation(ctx context.Context, c *api.OpenBaoCluster, job *batchv1.Job, complete bool) error {
	p := c.Status.RollingPreparation()
	if p == nil || p.SnapshotStopping || p.SnapshotJob != job.Name || job.UID == "" {
		return rollingAttemptChanged()
	}
	next := *p
	next.SnapshotUID = string(job.UID)
	next.SnapshotComplete = complete
	// A retry received while the worker is running cannot be reused if
	// that worker later fails. Removing the request cannot reset it.
	if retry := upgrade.RetryRequest(c); retry != "" {
		next.SnapshotRetry = retry
	}
	return m.savePreparation(ctx, c, &next)
}

func (m *Manager) superseded(c *api.OpenBaoCluster, p *api.RollingPreparation) bool {
	if p == nil || c.Status.Upgrade != nil {
		return false
	}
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
	if pending, err := m.stopPreparedSnapshot(ctx, c, p); err != nil || pending {
		return err
	}
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return err
	}
	if c.Status.CurrentVersion != p.FromVersion || string(sts.UID) != p.PoolUID {
		return rollingAttemptChanged()
	}
	if !portworkload.CurrentReplicasReady(sts) || !portworkload.RevisionsSettled(sts) {
		return nil
	}
	if err := m.savePreparation(ctx, c, nil); err != nil {
		return err
	}
	return m.releaseIdleUpgradeLock(ctx, logger, c)
}
