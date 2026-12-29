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
	m.recordBlueGreenUpgradeStart(logger, cluster)

	if outcome, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, logger, cluster); waiting || err != nil {
		return outcome, err
	}

	sts, err := m.readExecutionStatefulSet(ctx, cluster, portworkload.StableVoterStatefulSetName(cluster))
	if err != nil {
		return phaseOutcome{}, fmt.Errorf("capture Blue replica count: %w", err)
	}
	// Bootstrap uses one replica until initialization completes. Stay Idle until
	// infra applies the desired count so the upgrade cannot pin that temporary size.
	if *sts.Spec.Replicas != cluster.Spec.Replicas {
		logger.Info("Waiting for Blue replica reconciliation before starting upgrade",
			"statefulSetReplicas", *sts.Spec.Replicas, "desiredReplicas", cluster.Spec.Replicas)
		return requeueAfterOutcome(constants.RequeueShort), nil
	}
	core.CaptureBlueGreenTarget(cluster)
	cluster.Status.BlueGreen.BlueReplicas = *sts.Spec.Replicas
	cluster.Status.BlueGreen.GreenRevision = upgrade.RequestedGreenRevision(&cluster.Spec)
	return advance(openbaov1alpha1.PhaseDeployingGreen), nil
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
	if outcome, waiting, err := m.ensureGreenStatefulSetReady(ctx, logger, cluster, blueRevision, greenRevision); waiting || err != nil {
		return outcome, err
	}

	return advance(openbaov1alpha1.PhaseJoiningMesh), nil
}

func (m *Manager) createGreenStatefulSet(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, blueRevision string, greenRevision string) (phaseOutcome, error) {
	if m.workloadRuntime == nil {
		return phaseOutcome{}, fmt.Errorf("workload runtime is not configured")
	}

	configContent, err := configurationservice.Render(cluster, greenRenderOptions(cluster, blueRevision))
	if err != nil {
		return phaseOutcome{}, fmt.Errorf("failed to render config for Green cluster: %w", err)
	}

	greenImage, greenInitImage, err := m.prepareGreenStatefulSetImages(ctx, logger, cluster)
	if err != nil {
		return phaseOutcome{}, err
	}

	if err := m.workloadRuntime.EnsureStatefulSetWithRevision(ctx, logger, cluster, configContent, greenImage, greenInitImage, greenRevision, true); err != nil {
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

	return advance(openbaov1alpha1.PhaseSyncing), nil
}
