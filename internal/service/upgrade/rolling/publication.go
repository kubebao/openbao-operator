package rolling

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// Save permission before either StatefulSet write. After an interrupted apply
// the target on the original UID is sufficient to continue without rendering.
func (m *Manager) authorizeTransition(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, snapshot string) error {
	p, next := c.Status.RollingPreparation(), m.candidate
	if p == nil || p.Attempt == "" || !matchesPreparation(p, c, next) || p.TargetHash != next.TransitionHash || p.SnapshotJob != snapshot || p.SnapshotStopping ||
		snapshot != "" && (!p.SnapshotComplete || p.SnapshotUID == "") || !core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock) {
		return rollingAttemptChanged()
	}
	in, err := m.transitionInputs(c)
	if err != nil {
		return err
	}
	in.SnapshotUID, in.SnapshotPolicy = p.SnapshotUID, p.SnapshotPolicy
	progress := core.NewUpgradeProgress(c.Status.CurrentVersion, c.Spec.Version, in.Replicas)
	progress.ExecutionID, progress.Inputs, progress.PreUpgradeSnapshotJobName = "ondelete."+p.Attempt, in, snapshot
	if err := m.commitExecution(ctx, c, progress); err != nil {
		return err
	}
	metricsFor(c).IncrementTotal()
	logging.LogAuditEvent(logger, logging.EventUpgradeStarted, upgrade.UpgradeStartedAuditFields(c, progress.FromVersion, progress.TargetVersion))
	m.emitNormalEvent(c, upgrade.ReasonUpgradeStarted, upgrade.MessageUpgradeStarted, progress.FromVersion, progress.TargetVersion)
	return nil
}

func (m *Manager) transitionInputs(c *api.OpenBaoCluster) (*api.RollingUpgradeInputs, error) {
	n := m.candidate
	if n == nil || n.PublishVoters == nil || n.Voters == nil || n.Voters.UID == "" || n.VoterTarget == "" || n.TransitionHash == "" ||
		n.ResolvedImage == "" || n.ResolvedInitImage == "" || n.Voters.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return nil, portworkload.ErrVoterRolloutWaiting
	}
	replicas, err := portworkload.VoterReplicaCount(n.Voters)
	if err != nil {
		return nil, err
	}
	in := attemptInputs(c, replicas)
	in.TransitionHash, in.ResolvedImage, in.ResolvedInitImage = n.TransitionHash, n.ResolvedImage, n.ResolvedInitImage
	in.VoterUID, in.VoterTarget, in.VoterFence = string(n.Voters.UID), n.VoterTarget, n.Voters.Annotations[constants.AnnotationPublicationFence]
	in.VoterSource, err = portworkload.RollingTarget(n.Voters)
	if err != nil {
		return nil, err
	}
	in.ReadinessSeconds = readinessSeconds(in.Replicas, in.ReadReplicas, c.Spec.Probes)
	if in.ReadReplicas > 0 {
		if n.ReaderTarget == "" || n.PublishReaders == nil {
			return nil, portworkload.ErrVoterRolloutWaiting
		}
		in.ReaderTarget = n.ReaderTarget
		if n.Readers != nil {
			if !portworkload.IsReaderSet(c, n.Readers) || n.Readers.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
				return nil, portworkload.ErrVoterRolloutWaiting
			}
			in.ReaderUID = string(n.Readers.UID)
			in.ReaderSource, err = portworkload.RollingTarget(n.Readers)
			if err != nil {
				return nil, err
			}
		}
	}
	return &in, nil
}

func attemptInputs(cluster *api.OpenBaoCluster, voters int32) api.RollingUpgradeInputs {
	inputs := portworkload.RollingInputsFor(cluster).RollingUpgradeInputs
	inputs.Replicas = voters
	return inputs
}

// Transfer the snapshot receipt and retire its reservation in one write.
func (m *Manager) commitExecution(ctx context.Context, cluster *api.OpenBaoCluster, next *api.UpgradeProgress) error {
	if err := m.commitProgress(ctx, cluster, func(live *api.OpenBaoCluster) error {
		if err := confirmRollingStart(cluster, live); err != nil {
			return err
		}
		if portworkload.RollingInputsFor(live).Version != next.TargetVersion {
			return rollingAttemptChanged()
		}
		live.Status.SetRollingPreparation(nil)
		live.Status.Upgrade = next.DeepCopy()
		return nil
	}); err != nil {
		return fmt.Errorf("commit rolling upgrade execution: %w", err)
	}

	current := cluster.Status.Upgrade
	if current == nil || current.TargetVersion != next.TargetVersion {
		return rollingAttemptChanged()
	}
	if current.ExecutionID == "" && next.ExecutionID != "" {
		return m.failUnpersistedExecution(ctx, cluster)
	}
	if current.ExecutionID != next.ExecutionID || !ptr.Equal(current.Inputs, next.Inputs) {
		return rollingAttemptChanged()
	}
	return confirmSnapshotCheckpoint(&cluster.Status, next.PreUpgradeSnapshotJobName)
}

func (m *Manager) sameTransition(c *api.OpenBaoCluster) bool {
	in, n := portworkload.Transition(c), m.candidate
	policy, err := recoveryPolicy(c.Spec.Backup)
	if err != nil || in.SnapshotUID != "" && policy != "" && policy != in.SnapshotPolicy || in.SnapshotUID == "" && c.Spec.Upgrade != nil && c.Spec.Upgrade.PreUpgradeSnapshot {
		return false
	}
	return n != nil && n.PublishVoters != nil && n.TransitionHash == in.TransitionHash && n.ReaderTarget == in.ReaderTarget &&
		n.ResolvedImage == in.ResolvedImage && n.ResolvedInitImage == in.ResolvedInitImage && n.VoterTarget != ""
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

func (m *Manager) liveAuthorization(ctx context.Context, c *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
	live, err := m.readRollingStart(ctx, c)
	if err != nil {
		return nil, err
	}
	if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) || !live.Status.Initialized || live.Status.Upgrade.Failed() ||
		live.Status.Upgrade.CompletedAt != nil || time.Since(live.Status.Upgrade.StartedAt.Time) > rollingReadinessDeadline(live.Status.Upgrade.Inputs) {
		return nil, portworkload.ErrVoterRolloutWaiting
	}
	return live, nil
}

func (m *Manager) readRollingStart(ctx context.Context, cluster *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
	live := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return nil, fmt.Errorf("confirm rolling upgrade start: %w", err)
	}
	return live, confirmRollingStart(cluster, live)
}

func confirmRollingStart(cluster, live *api.OpenBaoCluster) error {
	sameAttempt := equality.Semantic.DeepEqual(cluster.Status.Upgrade, live.Status.Upgrade)
	if !portworkload.CurrentRollingRequest(cluster, live) || !sameAttempt || !ptr.Equal(cluster.Status.RollingPreparation(), live.Status.RollingPreparation()) {
		return operatorerrors.WrapTransientClusterState(fmt.Errorf("%w: rolling upgrade request changed before start", errRolloutRetry))
	}
	return nil
}
