package rolling

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portsecurity "github.com/kubebao/openbao-operator/internal/port/security"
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
	if n == nil || n.Publish == nil || n.Voters == nil || n.Voters.UID == "" || n.TargetHash == "" || n.TransitionHash == "" ||
		n.ResolvedImage == "" || n.ResolvedInitImage == "" || n.Voters.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return nil, portworkload.ErrVoterRolloutWaiting
	}
	replicas, err := portworkload.VoterReplicaCount(n.Voters)
	if err != nil {
		return nil, err
	}
	in := attemptInputs(c, replicas)
	in.TransitionHash, in.ResolvedImage, in.ResolvedInitImage = n.TransitionHash, n.ResolvedImage, n.ResolvedInitImage
	in.VoterUID, in.VoterTarget, in.VoterFence = string(n.Voters.UID), n.TargetHash, n.Voters.Annotations[constants.AnnotationPublicationFence]
	in.VoterSource, err = portworkload.RollingTarget(n.Voters)
	if err != nil {
		return nil, err
	}
	budget := c.Spec
	budget.Replicas = replicas
	in.ReadinessSeconds = int64(readinessDeadline(&budget, budget.Probes) / time.Second)
	if in.ReadReplicas > 0 {
		if n.ReaderHash == "" || n.PublishReaders == nil {
			return nil, portworkload.ErrVoterRolloutWaiting
		}
		in.ReaderTarget = n.ReaderHash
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

func (m *Manager) reconcileTransition(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, decision upgradeDecision) (recon.Result, error) {
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if decision.action == upgradeRetry {
		return wait, m.retryTransition(ctx, c, decision.retryRequest)
	}
	p := c.Status.Upgrade
	if p.Failure != nil || p.CompletedAt != nil || p.ExecutionID == "" || p.FromVersion != c.Status.CurrentVersion || p.StartedAt == nil {
		return wait, rollingAttemptChanged()
	}
	before := p.DeepCopy()
	if err := failUpgradeIfStartedTimeout(c, podReadyTimeout(portworkload.StableVoterStatefulSetName(c), c)); err != nil {
		m.recordUpgradeFailure(ctx, logger, c, before, upgrade.ReasonPodNotReady, err.Error(), "Failed to persist rollout timeout")
		return wait, err
	}
	result, err := m.advanceTransition(ctx, logger, c)
	if p.Failure != nil {
		m.recordUpgradeFailure(ctx, logger, c, before, p.Failure.Reason, p.Failure.Message, "Failed to persist step-down failure")
		return wait, err
	}
	if err != nil && !errors.Is(err, portworkload.ErrVoterRolloutWaiting) && !retryUpgradeStep(err) {
		return wait, err
	}
	if result.Converged {
		err = m.recordUpgradeCompletion(ctx, c, before)
	} else {
		if err != nil {
			logger.Info("Waiting for the authorized workload", "reason", err.Error())
		}
		upgrade.SetRunningProgressMetrics(metricsFor(c), p.Inputs.Replicas, len(p.CompletedPods), p.CurrentPartition)
		err = m.patchUpgradeStatus(ctx, c, before)
	}
	if err == nil {
		recordVoterDurations(c, before, result)
	}
	return wait, err
}

func (m *Manager) advanceTransition(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster) (portworkload.VoterRollout, error) {
	var result portworkload.VoterRollout
	in := portworkload.Transition(c)
	roller := m.voterRolloutGuard
	if roller == nil {
		return result, fmt.Errorf("voter rollout manager unavailable")
	}
	sts, _, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil {
		return result, err
	}
	if string(sts.UID) != in.VoterUID || sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType ||
		!portworkload.InstalledPool(c, sts, constants.LabelValueOpenBaoWorkloadPoolVoter) {
		return result, portworkload.ErrVoterRolloutWaiting
	}
	actual, err := portworkload.RollingTarget(sts)
	if err != nil {
		return result, err
	}
	published := portworkload.PublishedVoterTarget(c, sts, actual)
	// Operations also runs after a workload error. A stored template
	// proves publication, but cannot authorize a disruption under a
	// verification policy that this pass has not satisfied.
	if published && (portsecurity.IsMainImageVerificationEnabled(c) || portsecurity.IsOperatorImageVerificationEnabled(c)) && !m.candidate.VerifiedPublication(c) {
		return result, portworkload.ErrVoterRolloutWaiting
	}
	if !published {
		if actual != in.VoterSource || !m.sameTransition(c) {
			return result, portworkload.ErrVoterRolloutWaiting
		}
		if in.VoterTarget != m.candidate.TargetHash || in.VoterFence != sts.Annotations[constants.AnnotationPublicationFence] {
			return result, m.refreshProposal(ctx, c, in, m.candidate.TargetHash)
		}
	}
	if err := m.transitionReaders(ctx, logger, c, roller, !published); err != nil {
		return result, err
	}
	authorize := func() error {
		if err := m.transitionReaders(ctx, logger, c, roller, false); err != nil {
			return err
		}
		_, err := m.liveAuthorization(ctx, c)
		return err
	}
	if !published {
		if err := m.voterRolloutGuard.CheckVoterRollout(ctx, logger, c, sts, nil, false); err != nil {
			return result, err
		}
		live, err := m.liveAuthorization(ctx, c)
		if err != nil {
			return result, err
		}
		m.candidate.BeforeVoters = authorize
		_, err = m.candidate.Publish(ctx, logger, live)
		return result, err
	}
	return m.rollPublishedVoters(ctx, logger, c, sts, authorize)
}

func (m *Manager) rollPublishedVoters(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, authorize func() error) (portworkload.VoterRollout, error) {
	in := portworkload.Transition(c)
	if sts.Annotations[constants.AnnotationVoterTemplateVersion] != c.Status.Upgrade.TargetVersion ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != in.ResolvedImage ||
		portworkload.ConfigInitContainerImage(&sts.Spec.Template.Spec) != in.ResolvedInitImage {
		return portworkload.VoterRollout{}, portworkload.ErrVoterRolloutWaiting
	}
	result, err := m.voterRolloutGuard.RollVoters(ctx, logger, c, sts, func(leader string) error {
		if err := authorize(); err != nil || leader == "" {
			return err
		}
		return permitStepDown(logger, c, leader)
	})
	if err != nil {
		return portworkload.VoterRollout{}, err
	}
	done, err := m.verifyVoterProgress(ctx, logger, c, sts, result)
	if result.Converged && !done {
		// Final probes can invalidate the inventory. Keep the last confirmed
		// ordinals until we can confirm the same voters through the probes.
		return portworkload.VoterRollout{}, err
	}
	p := c.Status.Upgrade
	p.CompletedPods = result.Completed
	p.CurrentPartition = in.Replicas
	for range result.Completed {
		p.CurrentPartition--
	}
	return result, err
}

func (m *Manager) verifyVoterProgress(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, sts *appsv1.StatefulSet, result portworkload.VoterRollout) (bool, error) {
	p := c.Status.Upgrade
	if result.SteppingDown != "" {
		err := result.StepDownError
		if portopenbao.IsStatus(err, http.StatusUnauthorized) || portopenbao.IsStatus(err, http.StatusForbidden) {
			metricsFor(c).IncrementStepDownFailures()
			core.SetUpgradeFailed(&c.Status, upgrade.ReasonStepDownFailed, err.Error())
			return false, err
		}
		return false, nil
	}
	if p.LastStepDownTime != nil {
		logStepDown(logger, c, logging.EventStepDownCompleted, c.Status.ActiveLeader)
	}
	p.LastStepDownTime = nil
	if !result.Converged {
		return false, nil
	}
	pods := result.Pods
	if ready, err := m.poolHealthy(ctx, logger, c, sts, pods); err != nil || !ready {
		return false, err
	}
	// The API probes can span another replacement. Confirm the same UIDs.
	for i := range pods {
		pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, pods[i].Name)
		if err != nil || pod.UID != pods[i].UID || !portworkload.ReadyWithPublishedConfig(sts, pod) {
			return false, portworkload.ErrVoterRolloutWaiting
		}
	}
	current, _, err := m.getVoterRolloutStatefulSet(ctx, c)
	if err != nil || current.UID != sts.UID || current.ResourceVersion != sts.ResourceVersion {
		return false, portworkload.ErrVoterRolloutWaiting
	}
	return true, nil
}

func (m *Manager) sameTransition(c *api.OpenBaoCluster) bool {
	in, n := portworkload.Transition(c), m.candidate
	policy, err := recoveryPolicy(c.Spec.Backup)
	if err != nil || in.SnapshotUID != "" && policy != "" && policy != in.SnapshotPolicy || in.SnapshotUID == "" && c.Spec.Upgrade != nil && c.Spec.Upgrade.PreUpgradeSnapshot {
		return false
	}
	return n != nil && n.Publish != nil && n.TransitionHash == in.TransitionHash && n.ReaderHash == in.ReaderTarget &&
		n.ResolvedImage == in.ResolvedImage && n.ResolvedInitImage == in.ResolvedInitImage && n.TargetHash != ""
}

func (m *Manager) liveAuthorization(ctx context.Context, c *api.OpenBaoCluster) (*api.OpenBaoCluster, error) {
	live, err := m.readRollingStart(ctx, c)
	if err != nil {
		return nil, err
	}
	if !core.IsUpgradeOperationLockHeldByUs(live.Status.OperationLock) || !live.Status.Initialized || live.Status.Upgrade.Failure != nil ||
		live.Status.Upgrade.CompletedAt != nil || time.Since(live.Status.Upgrade.StartedAt.Time) > rollingReadinessDeadline(live) {
		return nil, portworkload.ErrVoterRolloutWaiting
	}
	return live, nil
}

// A successful reader apply is not convergence. Verify the original set,
// the exact template, the mounted bytes and each ready, healthy reader.
func (m *Manager) transitionReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, roller portworkload.VoterRoller, publish bool) error {
	in := portworkload.Transition(c)
	if in.ReadReplicas == 0 {
		return nil
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	err := m.jobReader().Get(ctx, key, sts)
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return err
	}
	actual := ""
	if !missing {
		if !portworkload.IsReaderSet(c, sts) || sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
			return portworkload.ErrVoterRolloutWaiting
		}
		actual, err = portworkload.RollingTarget(sts)
		if err != nil {
			return err
		}
		if in.ReaderUID == "" && publish && actual == in.ReaderTarget && sts.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID {
			in.ReaderUID = string(sts.UID)
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	if string(sts.UID) != in.ReaderUID {
		return portworkload.ErrVoterRolloutWaiting
	}
	if actual != in.ReaderTarget {
		if !publish || actual != in.ReaderSource || m.candidate.PublishReaders == nil {
			return portworkload.ErrVoterRolloutWaiting
		}
		live, err := m.liveAuthorization(ctx, c)
		if err != nil {
			return err
		}
		if _, err := m.candidate.PublishReaders(ctx, logger, live); err != nil {
			return err
		}
		return portworkload.ErrVoterRolloutWaiting
	}
	return m.verifyReaders(ctx, logger, c, roller, sts)
}

func (m *Manager) verifyReaders(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, roller portworkload.VoterRoller, sts *appsv1.StatefulSet) error {
	in := portworkload.Transition(c)
	if !poolConverged(sts, in.ReadReplicas) || !portworkload.CurrentReplicasReady(sts) || portworkload.VoterPartition(sts) != 0 ||
		portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) != in.ResolvedImage {
		return portworkload.ErrVoterRolloutWaiting
	}
	if err := roller.CheckReaderConfig(ctx, c, sts); err != nil {
		return err
	}
	for ordinal := range in.ReadReplicas {
		pod, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil || !portworkload.ReadyWithPublishedConfig(sts, pod) {
			return portworkload.ErrVoterRolloutWaiting
		}
		healthy, err := m.podHealthy(ctx, logger, c, pod.Name)
		if err != nil || !healthy {
			return portworkload.ErrVoterRolloutWaiting
		}
		current, err := resourceapply.ReadVoter(ctx, m.jobReader(), sts, pod.Name)
		if err != nil || current.UID != pod.UID || !portworkload.ReadyWithPublishedConfig(sts, current) {
			return portworkload.ErrVoterRolloutWaiting
		}
	}
	current, err := m.getReadReplicaStatefulSet(ctx, c)
	if err != nil || current.UID != sts.UID || current.ResourceVersion != sts.ResourceVersion {
		return portworkload.ErrVoterRolloutWaiting
	}
	return nil
}

func (m *Manager) retryTransition(ctx context.Context, c *api.OpenBaoCluster, request string) error {
	old := portworkload.Transition(c)
	in, err := m.transitionInputs(c)
	if err != nil {
		return err
	}
	if _, err := m.readRollingStart(ctx, c); err != nil {
		return err
	}
	if request == "" || !core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock) || in.VoterUID != old.VoterUID ||
		in.ReaderUID != old.ReaderUID || in.Replicas != old.Replicas || in.ReadReplicas != old.ReadReplicas ||
		in.VoterSource != old.VoterSource && in.VoterSource != old.VoterTarget ||
		in.ReaderSource != old.ReaderSource && in.ReaderSource != old.ReaderTarget {
		return rollingAttemptChanged()
	}
	// Retrying before publication must still pass the original full-health
	// gate. Only a proved earlier publication can have mixed revisions.
	if in.VoterSource == old.VoterTarget && m.candidate.Voters.Annotations[constants.AnnotationPoolAttempt] == c.Status.Upgrade.ExecutionID {
		in.VoterCorrection = true
	} else if in.VoterSource == old.VoterSource {
		in.VoterCorrection = old.VoterCorrection
	} else {
		return rollingAttemptChanged()
	}
	in.SnapshotUID, in.SnapshotPolicy = old.SnapshotUID, old.SnapshotPolicy
	// Invalidate outstanding writes on both UIDs before changing the grant.
	for _, set := range []*appsv1.StatefulSet{m.candidate.Readers, m.candidate.Voters} {
		if set == nil {
			continue
		}
		next := set.DeepCopy()
		metav1.SetMetaDataAnnotation(&next.ObjectMeta, constants.AnnotationPublicationFence, string(uuid.NewUUID()))
		if err := resourceapply.PatchVoterRollout(ctx, m.client, set, next); err != nil {
			return err
		}
		if set == m.candidate.Voters {
			in.VoterFence = next.Annotations[constants.AnnotationPublicationFence]
		}
	}
	id := "ondelete." + string(uuid.NewUUID())
	return m.commitProgress(ctx, c, func(live *api.OpenBaoCluster) error {
		if err := confirmRollingStart(c, live); err != nil {
			return err
		}
		if err := acceptRetry(c, live, request, id, *in); err != nil {
			return err
		}
		live.Status.Upgrade.CompletedPods = nil
		live.Status.Upgrade.CurrentPartition = in.Replicas
		return nil
	})
}
