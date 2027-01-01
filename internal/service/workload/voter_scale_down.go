package workload

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type voterScaleDownAction uint8

const (
	checkScaleDownSafety voterScaleDownAction = iota
	backfillVoterOwnerUID
	waitForVoterPublication
	continueVoterRollout
)

// VoterChange selects one intermediate without changing the request.
type VoterChange struct {
	Replicas int32
	Action   VoterAction
}

type VoterAction uint8

const (
	ReconcileVoters VoterAction = iota
	FinishVoterRollout
	GrowServingVoters
	PrepareVoterUpgrade
)

// PreparingUpgrade holds publication while growing the serving population
// or preparing the upgrade itself.
func (v VoterChange) PreparingUpgrade() bool {
	return v.Action == PrepareVoterUpgrade || v.Action == GrowServingVoters
}

// AssessVoters selects the next voter change. A new image at the installed
// version is an ordinary rollout. Only a version change prepares an upgrade.
func AssessVoters(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec) VoterChange {
	request := VoterChange{Replicas: spec.Replicas, Action: ReconcileVoters}
	if sts == nil || sts.Spec.Replicas == nil || spec.SkipReconciliation {
		return request
	}
	// A retry and an active transition both own the serving count.
	if cluster.Status.Upgrade != nil {
		return VoterChange{Replicas: *sts.Spec.Replicas}
	}
	if skipVoterRollout(cluster) || !pendingVersionUpgrade(cluster) {
		return request
	}
	return readVoterTemplate(sts).assessUpgrade(cluster, spec)
}

func (v voterTemplate) assessUpgrade(cluster *api.OpenBaoCluster, spec StatefulSetSpec) VoterChange {
	current := *v.sts.Spec.Replicas
	switch {
	case v.workloadOwnsRollout(cluster):
		return VoterChange{Replicas: current, Action: FinishVoterRollout}
	case spec.Replicas > current:
		// New ordinals join on the serving version before the upgrade.
		return VoterChange{Replicas: spec.Replicas, Action: GrowServingVoters}
	default:
		return VoterChange{Replicas: current, Action: PrepareVoterUpgrade}
	}
}

// VoterScaleDownResult distinguishes an ownership check from a rollout hold,
// including when the check returns an error.
type VoterScaleDownResult uint8

const (
	VoterScaleDownCheckSafety VoterScaleDownResult = iota + 1
	VoterScaleDownWaitForOwner
	VoterScaleDownWaitForRollout
)

// ReconcileVoterRolloutBeforeScaleDown finishes an ordinary rollout at its
// published size before preparing a peer removal. The rollout guard requires
// all published voters in Raft.
func (m *Manager) ReconcileVoterRolloutBeforeScaleDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet,
	render func() (string, error), ensureRolloutInputs func(content string, finishingRepair bool) (bool, error),
) (VoterScaleDownResult, error) {
	template := readVoterTemplate(sts)
	action := template.planVoterScaleDown(cluster, spec)
	switch action {
	case checkScaleDownSafety:
		return VoterScaleDownCheckSafety, nil
	case backfillVoterOwnerUID:
		return VoterScaleDownWaitForOwner, m.RecordLegacyOwner(ctx, cluster, sts)
	case continueVoterRollout:
		// Check the configuration published at the current replica count.
	default:
		logger.Info("Waiting for the published voter template before scale down", "statefulset", sts.Name)
		return VoterScaleDownWaitForRollout, nil
	}
	content, available, err := m.ensureMountedConfig(ctx, cluster, sts, configMapNameForSpec(cluster, spec), render)
	if err != nil || !available {
		logger.Info("Waiting for the mounted voter configuration before replacement", "statefulset", sts.Name)
		return VoterScaleDownWaitForRollout, err
	}
	// Do not require access to a retired Secret to record an already
	// completed replacement. The rollout still verifies every UID and Raft.
	settled := portworkload.CurrentReplicasReady(sts) && portworkload.RevisionsSettled(sts)
	if settled {
		err = m.checkPoolPods(ctx, sts, func(_ int32, pod *corev1.Pod) bool { return podUsesConfig(pod, sts) })
		if err != nil && !errors.Is(err, portworkload.ErrVoterTemplateRolloutPending) {
			return VoterScaleDownWaitForRollout, err
		}
		settled = err == nil
	}
	if ready, err := ensureRolloutInputs(content, settled); err != nil || !ready {
		return VoterScaleDownWaitForRollout, err
	}
	_, err = m.rollOrdinary(ctx, logger, cluster, sts)
	return VoterScaleDownWaitForRollout, err
}

func (v voterTemplate) planVoterScaleDown(cluster *api.OpenBaoCluster, spec StatefulSetSpec) voterScaleDownAction {
	if !cluster.Status.Initialized {
		return checkScaleDownSafety
	}
	if !portworkload.ServingPoolKnown(cluster) {
		return waitForVoterPublication
	}
	if v.matchingRevisionsWithoutHold(cluster) {
		return v.beforeVoterRemoval(spec)
	}
	if spec.SkipReconciliation || skipVoterRollout(cluster) || cluster.Status.CurrentVersion == "" {
		return waitForVoterPublication
	}
	if _, ok := portworkload.VoterTemplateSource(cluster, v.sts); !ok || !observedVoterRevision(v.sts) || !v.workloadOwnsRollout(cluster) {
		return waitForVoterPublication
	}
	return continueVoterRollout
}

// VoterRevisionsConverged reports whether a fresh StatefulSet observation
// rules out a pending template replacement. It does not establish readiness.
func VoterRevisionsConverged(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.DeletionTimestamp.IsZero() &&
		sts.Status.ObservedGeneration >= sts.Generation && portworkload.ServingRevision(sts) != "" &&
		readVoterTemplate(sts).matchingRevisionsWithoutHold(cluster) &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

func (v voterTemplate) matchingRevisionsWithoutHold(cluster *api.OpenBaoCluster) bool {
	return !v.hasReplacementHold(cluster) && !v.hasDistinctRevisions() && portworkload.ServingRevision(v.sts) == v.sts.Status.UpdateRevision
}

func (v voterTemplate) beforeVoterRemoval(spec StatefulSetSpec) voterScaleDownAction {
	sts := v.sts
	// The count patch bypasses the normal apply that records a legacy UID.
	if !portworkload.CurrentReplicasReady(sts) {
		return checkScaleDownSafety
	}
	if _, stamped := sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; !stamped && !spec.SkipReconciliation &&
		sts.DeletionTimestamp.IsZero() && spec.Replicas < *sts.Spec.Replicas {
		return backfillVoterOwnerUID
	}
	return checkScaleDownSafety
}
