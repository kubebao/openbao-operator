package rolling

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portsecurity "github.com/kubebao/openbao-operator/internal/port/security"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func (m *Manager) reconcileTransition(ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster, decision upgradeDecision) (recon.Result, error) {
	wait := recon.Result{RequeueAfter: constants.RequeueShort}
	if decision.action == upgradeRetry {
		return wait, m.retryTransition(ctx, c, decision.retryRequest)
	}
	p := c.Status.Upgrade
	if p.FromVersion != c.Status.CurrentVersion {
		return wait, rollingAttemptChanged()
	}
	before := p.DeepCopy()
	timeout := podReadyTimeout(portworkload.StableVoterStatefulSetName(c), p.Inputs)
	if err := failUpgradeIfTimestampTimeout(c, p.StartedAt, timeout); err != nil {
		m.recordUpgradeFailure(ctx, logger, c, before, upgrade.ReasonPodNotReady, err.Error(), "Failed to persist rollout timeout")
		return wait, err
	}
	result, err := m.advanceTransition(ctx, logger, c)
	if p.Failed() {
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
	if m.rollout == nil {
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
	if published && (portsecurity.IsMainImageVerificationEnabled(c) || portsecurity.IsOperatorImageVerificationEnabled(c)) && !m.candidate.ImagePolicyAllowsPublication(c) {
		return result, portworkload.ErrVoterRolloutWaiting
	}
	if !published {
		if actual != in.VoterSource || !m.sameTransition(c) {
			return result, portworkload.ErrVoterRolloutWaiting
		}
		if in.VoterTarget != m.candidate.VoterTarget || in.VoterFence != sts.Annotations[constants.AnnotationPublicationFence] {
			return result, m.refreshProposal(ctx, c, in, m.candidate.VoterTarget)
		}
	}
	authorize := func() error {
		if err := m.checkPublishedReaders(ctx, logger, c); err != nil {
			return err
		}
		_, err := m.liveAuthorization(ctx, c)
		return err
	}
	if !published {
		if err := m.reconcileReaders(ctx, logger, c); err != nil {
			return result, err
		}
		if err := m.rollout.ReconcileVoterPublicationReadiness(ctx, logger, c, sts); err != nil {
			return result, err
		}
		live, err := m.liveAuthorization(ctx, c)
		if err != nil {
			return result, err
		}
		_, err = m.candidate.PublishVoters(ctx, logger, live, authorize)
		return result, err
	}
	if err := m.checkPublishedReaders(ctx, logger, c); err != nil {
		return result, err
	}
	return m.rollPublishedVoters(ctx, logger, c, sts, authorize)
}

var errRolloutRetry = errors.New("retry after observing the rolling upgrade")

// A brief API error or a lost reply does not fail an upgrade. The next pass
// reads the voters again before it repeats a write, because the write can have
// committed. The readiness deadline limits the retries.
func retryUpgradeStep(err error) bool {
	return errors.Is(err, errRolloutRetry) || operatorerrors.IsTransientKubernetesAPI(err) ||
		operatorerrors.IsInterruptedResponse(err)
}
