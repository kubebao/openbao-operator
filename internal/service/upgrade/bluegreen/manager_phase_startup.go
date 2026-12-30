package bluegreen

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/labels"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	configurationservice "github.com/kubebao/openbao-operator/internal/service/configuration"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

// handlePhaseIdle transitions from Idle to DeployingGreen when an upgrade is detected.
func (m *Manager) handlePhaseIdle(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	bg := cluster.Status.BlueGreen
	// An older in-flight snapshot can already be running without a recorded
	// Blue UID. Observe it before consulting a replacement request.
	legacy := bg.OperationID != "" && bg.Commitment == nil
	if legacy {
		if outcome, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, logger, cluster); waiting || err != nil {
			return outcome, err
		}
	}
	target, ready, err := m.prepareGreenTarget(ctx, logger, cluster)
	if err != nil || !ready {
		return requeueAfterOutcome(constants.RequeueShort), err
	}
	if !legacy {
		if outcome, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, logger, cluster); waiting || err != nil {
			return outcome, err
		}
	}
	core.CaptureBlueGreenTarget(cluster)
	if !legacy {
		bg.GreenImage = target.image
	}
	bg.GreenRevision = upgrade.RequestedGreenRevision(&cluster.Spec)
	return advance(openbaov1alpha1.PhaseDeployingGreen), nil
}

// A partial bootstrap population cannot establish the upgrade target. A
// pending snapshot remains useful only for the source and request it reserved.
func (m *Manager) blueForUpgrade(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (*appsv1.StatefulSet, error) {
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return nil, fmt.Errorf("blue/green status is nil")
	}
	sts, err := m.readExecutionStatefulSet(ctx, cluster, portworkload.StableVoterStatefulSetName(cluster))
	if err != nil {
		return nil, fmt.Errorf("capture Blue replica count: %w", err)
	}
	if bg.Commitment != nil && (!ownedPool(cluster, sts, bg.BlueRevision) || sts.UID != bg.Commitment.BlueUID) {
		return nil, fmt.Errorf("the Blue voters changed during snapshot preparation")
	}
	if *sts.Spec.Replicas == cluster.Spec.Replicas {
		return sts, nil
	}
	if bg.OperationID == "" && !core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		return nil, nil
	}
	return nil, m.abandonIdleUpgrade(ctx, logger, cluster)
}

func (m *Manager) prepareGreenTarget(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (greenWorkload, bool, error) {
	bg := cluster.Status.BlueGreen
	sts, err := m.blueForUpgrade(ctx, logger, cluster)
	if err != nil || sts == nil {
		return greenWorkload{}, false, err
	}
	if bg.OperationID != "" && bg.Commitment == nil {
		return greenWorkload{}, true, nil
	}
	target, err := m.resolveGreen(ctx, logger, cluster)
	if err != nil {
		return greenWorkload{}, false, err
	}
	if bg.Commitment == nil {
		return target, true, m.acceptGreen(logger, cluster, sts, target)
	}
	if bg.Commitment.TargetHash != target.hash {
		return greenWorkload{}, false, m.abandonIdleUpgrade(ctx, logger, cluster)
	}
	// A replacement request may have a different hook. Enforce the accepted
	// requirements only after proving this is still the reserved workload.
	changed, err := strengthenRequirements(cluster)
	return target, !changed, err
}

// handlePhaseDeployingGreen creates the Green StatefulSet.
// IMPORTANT: Green pods must join the existing Blue cluster as non-voters, not initialize a new cluster.
func (m *Manager) handlePhaseDeployingGreen(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	greenRevision := cluster.Status.BlueGreen.GreenRevision
	blueRevision := cluster.Status.BlueGreen.BlueRevision
	logger = logger.WithValues("greenRevision", greenRevision, "blueRevision", blueRevision)

	if outcome, waiting, err := m.ensureBlueClusterReadyForGreen(ctx, logger, cluster, blueRevision); waiting || err != nil {
		return outcome, err
	}
	if outcome, waiting, err := m.ensureGreenStatefulSetReady(ctx, logger, cluster, greenRevision); waiting || err != nil {
		return outcome, err
	}

	return advance(openbaov1alpha1.PhaseJoiningMesh), nil
}

func (m *Manager) createGreenStatefulSet(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, greenRevision string) (phaseOutcome, error) {
	if m.workloadRuntime == nil {
		return phaseOutcome{}, fmt.Errorf("workload runtime is not configured")
	}

	target, err := m.resolveGreen(ctx, logger, cluster)
	if err != nil {
		return phaseOutcome{}, err
	}
	if commit := cluster.Status.BlueGreen.Commitment; commit != nil {
		if commit.GreenUID != "" || commit.TargetHash != target.hash {
			return phaseOutcome{}, fmt.Errorf("the Green workload changed before publication")
		}
		if err := m.verifyBlue(ctx, cluster); err != nil {
			return phaseOutcome{}, err
		}
		if err := m.checkLiveExecution(ctx, cluster); err != nil {
			return phaseOutcome{}, err
		}
	}

	if err := m.workloadRuntime.EnsureStatefulSetWithRevision(ctx, logger, cluster, target.config, target.image, target.init, greenRevision, true); err != nil {
		return phaseOutcome{}, fmt.Errorf("failed to create Green StatefulSet: %w", err)
	}

	logger.Info("Created Green StatefulSet", "greenRevision", greenRevision)
	return requeueAfterOutcome(constants.RequeueShort), nil
}

func greenRenderOptions(cluster *openbaov1alpha1.OpenBaoCluster, blueRevision string) configurationservice.RenderOptions {
	return configurationservice.RenderOptions{
		TargetRevisionForJoin:  blueRevision,
		RetryJoinLabelSelector: blueRetryJoinLabelSelector(cluster, blueRevision),
		RetryJoinAsNonVoter:    true,
	}
}

func blueRetryJoinLabelSelector(cluster *openbaov1alpha1.OpenBaoCluster, blueRevision string) string {
	if strings.TrimSpace(blueRevision) != "" || cluster == nil || cluster.Status.BlueGreen == nil {
		return ""
	}

	controllerRevision := strings.TrimSpace(cluster.Status.BlueGreen.BlueControllerRevision)
	if controllerRevision == "" {
		return ""
	}

	selector := resourceidentity.VoterPodSelectorLabels(cluster)
	selector[appsv1.ControllerRevisionHashLabelKey] = controllerRevision
	return labels.Set(selector).String()
}

func (m *Manager) prepareGreenStatefulSetImages(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (string, string, error) {
	greenImage := resourceidentity.OpenBaoSpecImage(cluster)
	verifiedGreenDigest, err := m.verifyImageDigest(ctx, logger, cluster, greenImage, constants.ReasonBlueGreenImageVerificationFailed, "Green image verification failed")
	if err != nil {
		return "", "", err
	}
	if verifiedGreenDigest != "" {
		greenImage = verifiedGreenDigest
	}

	initImage, err := portworkload.ResolveInitContainerImage(cluster.Spec.InitContainer)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve Green init container image: %w", err)
	}

	verifiedInitContainerDigest, err := m.verifyOperatorImageDigest(ctx, logger, cluster, initImage, constants.ReasonInitContainerImageVerificationFailed, "Green init container image verification failed")
	if err != nil {
		return "", "", err
	}
	if verifiedInitContainerDigest != "" {
		initImage = verifiedInitContainerDigest
	}

	return greenImage, initImage, nil
}

// handlePhaseJoiningMesh joins Green pods to the Raft cluster as non-voters.
func (m *Manager) handlePhaseJoiningMesh(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (phaseOutcome, error) {
	if cluster.Status.BlueGreen == nil {
		return phaseOutcome{}, fmt.Errorf("blue/green status is nil")
	}

	step, err := m.runExecutorJobStep(ctx, logger, cluster, ActionJoinGreenNonVoters, "job failure threshold exceeded")
	if err != nil {
		return phaseOutcome{}, err
	}
	if !step.Completed {
		return step.Outcome, nil
	}

	bg := cluster.Status.BlueGreen
	if bg.Commitment == nil {
		return advance(openbaov1alpha1.PhaseSyncing), nil
	}
	binding, err := m.observeCandidate(ctx, cluster)
	if err != nil || binding == "" {
		return requeueAfterOutcome(constants.RequeueShort), err
	}
	return beginSync(bg, binding)
}
