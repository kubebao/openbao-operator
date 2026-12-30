package workload

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type voterScaleDownAction uint8

const (
	checkScaleDownSafety voterScaleDownAction = iota
	backfillVoterOwnerUID
	waitForVoterPublication
	continueVoterRollout
	verifyCurrentVoterImage
	checkDeferredVoterInputs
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
	WithdrawVoterUpgrade
	PrepareVoterUpgrade
	RefreshVoterUpgrade
	comparePublishedImages
)

// RefreshOnly requires an observation at the published count before either
// pool changes size. A withdrawal restores the serving version.
func (v VoterChange) RefreshOnly() bool {
	return v.Action == WithdrawVoterUpgrade || v.Action == RefreshVoterUpgrade
}

func (v VoterChange) Upgrade() bool {
	return v.Action == PrepareVoterUpgrade || v.Action == RefreshVoterUpgrade
}

// AssessVoters checks running images only for a same-version template
// already published by this generation. An older controller can leave
// either a locked image change or an ordinary configuration rollout.
func (m *Manager) AssessVoters(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec) (VoterChange, error) {
	change := assessVoters(cluster, sts, spec)
	if change.Action != comparePublishedImages {
		return change, nil
	}
	if err := resourceownership.RequireOwnerProof("assess published voter images", sts, cluster); err != nil {
		return VoterChange{}, err
	}
	state, err := m.comparePrefixRollout(ctx, cluster, sts)
	if err != nil {
		return VoterChange{}, err
	}
	switch state {
	case portworkload.PrefixUnchanged:
		return VoterChange{Replicas: spec.Replicas}, nil
	case portworkload.PrefixUpgrade:
		return readVoterTemplate(sts).assessUpgrade(cluster, spec), nil
	default:
		return VoterChange{}, portworkload.ErrVoterRolloutWaiting
	}
}

func assessVoters(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec) VoterChange {
	request := VoterChange{Replicas: spec.Replicas, Action: ReconcileVoters}
	if sts == nil || sts.Spec.Replicas == nil || spec.SkipReconciliation {
		return request
	}
	v := readVoterTemplate(sts)
	current := *sts.Spec.Replicas
	// A failed attempt can still need all of its voters for repair.
	// An edit cannot add ordinals to the retry checkpoint.
	if v.retainFailedPopulation(cluster, spec.Replicas) {
		return VoterChange{Replicas: current}
	}
	if skipVoterRollout(cluster) {
		return request
	}
	image := getContainerImage(cluster, spec.Image)
	if v.withdrawalRequested(cluster, image) {
		return VoterChange{Replicas: current, Action: WithdrawVoterUpgrade}
	}
	if v.currentGeneration(cluster) && !v.hasReplacementHold() && portworkload.SameServerVersion(cluster) &&
		portworkload.NeedsVoterImageCheck(cluster, sts) && image == portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec) {
		return VoterChange{Replicas: current, Action: comparePublishedImages}
	}
	if !v.upgradeRequested(cluster, image) {
		return request
	}
	return v.assessUpgrade(cluster, spec)
}

func (v voterTemplate) assessUpgrade(cluster *api.OpenBaoCluster, spec StatefulSetSpec) VoterChange {
	current := *v.sts.Spec.Replicas
	if v.workloadOwnsRollout(cluster) && (v.hasDistinctRevisions() || v.hasReplacementHold()) {
		return VoterChange{Replicas: current, Action: FinishVoterRollout}
	}
	// A new attempt can only start once the selected population exists.
	// Grow first when the retained revision can still join the serving pool.
	if spec.Replicas > current && portworkload.RollingVoters(cluster, v.sts) > current {
		return VoterChange{Replicas: spec.Replicas, Action: GrowServingVoters}
	}
	if v.staleUpgrade(cluster) {
		return VoterChange{Replicas: current, Action: RefreshVoterUpgrade}
	}
	return VoterChange{Replicas: current, Action: PrepareVoterUpgrade}
}

func (v voterTemplate) upgradeRequested(cluster *api.OpenBaoCluster, image string) bool {
	return pendingVersionUpgrade(cluster) || v.heldPrefixImage(cluster) || v.singleVoterPrefixHold(cluster) ||
		legacyVoterDigest(cluster, v.sts, image) != "" ||
		portworkload.VersionPrefixDiffers(cluster) && image != portworkload.OpenBaoContainerImage(&v.sts.Spec.Template.Spec)
}

func (v voterTemplate) needsFrozenRefresh(cluster *api.OpenBaoCluster, image string) bool {
	if v.withdrawalRequested(cluster, image) {
		return v.canWithdrawVoters(cluster)
	}
	return v.staleUpgrade(cluster)
}

func (v voterTemplate) staleUpgrade(cluster *api.OpenBaoCluster) bool {
	// A replica edit or a return to the target after a blocked withdrawal
	// invalidates the source generation. Revalidate at the live count.
	staleTarget := pendingVersionUpgrade(cluster) && !v.publishedUpgrade(cluster) &&
		v.version != "" && semver.SameVersion(v.version, cluster.Spec.Version)
	stalePrefix := v.heldPrefixImage(cluster) && !v.currentGeneration(cluster)
	return (staleTarget || stalePrefix) && v.observedFrozen(cluster) && portworkload.CurrentReplicasReady(v.sts)
}

func (v voterTemplate) withdrawalRequested(cluster *api.OpenBaoCluster, image string) bool {
	if skipVoterRollout(cluster) {
		return false
	}
	if v.heldPrefixImage(cluster) || v.singleVoterPrefixHold(cluster) {
		// A legacy digest change can keep the same version spelling.
		// Only a return to the original image withdraws that change.
		if source := v.sts.Annotations[constants.AnnotationVoterDigestSource]; source != "" {
			return portworkload.SameServerVersion(cluster) && image == source
		}
		return portworkload.SameServerVersion(cluster) && cluster.Spec.Version != v.version
	}
	return v.changesVersion(cluster) && portworkload.SameServerVersion(cluster)
}

// A withdrawal needs either the original fingerprint or the protected
// single-voter publication. Neither proof permits activation.
func (v voterTemplate) canWithdrawVoters(cluster *api.OpenBaoCluster) bool {
	if v.hasReplacementHold() || !v.hasDistinctRevisions() || !v.frozenAtCurrentRevision() {
		return false
	}
	if v.marker != "" {
		return v.observedFrozen(cluster)
	}
	source, ok := v.observedSourceGeneration(cluster)
	return ok && source < cluster.Generation
}

func (v voterTemplate) holdsUpgradeGrowth(cluster *api.OpenBaoCluster) bool {
	return cluster.Spec.Replicas > *v.sts.Spec.Replicas && pendingVersionUpgrade(cluster) &&
		!v.deferred && v.repair == "" && v.version == cluster.Spec.Version && portworkload.VoterPartition(v.sts) >= cluster.Spec.Replicas
}

// A failed attempt retains its selected population. Older failures
// without recorded inputs can still have an OnDelete retry in progress.
func (v voterTemplate) retainFailedPopulation(cluster *api.OpenBaoCluster, requested int32) bool {
	progress := cluster.Status.Upgrade
	if progress == nil || progress.Failure == nil {
		return false
	}
	sts := v.sts
	if progress.Inputs != nil || requested > *sts.Spec.Replicas {
		return true
	}
	return cluster.Status.Initialized && portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate &&
		progress.TargetVersion == cluster.Spec.Version && v.retry == voterRetryHoldValue && v.repair == "" &&
		sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType && sts.DeletionTimestamp == nil &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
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
	render func() (string, error), checkRollout func(content string, finishingRepair bool) (bool, error),
) (VoterScaleDownResult, error) {
	template := readVoterTemplate(sts)
	action := template.planVoterScaleDown(cluster, spec)
	switch action {
	case checkScaleDownSafety:
		return VoterScaleDownCheckSafety, nil
	case backfillVoterOwnerUID:
		return VoterScaleDownWaitForOwner, m.RecordLegacyOwner(ctx, cluster, sts)
	case waitForVoterPublication:
		logger.Info("Waiting for the published voter template before scale down", "statefulset", sts.Name)
		return VoterScaleDownWaitForRollout, nil
	case verifyCurrentVoterImage:
		matches, err := m.currentVotersMatchPublication(ctx, template, cluster.Status.CurrentVersion)
		if err != nil || !matches {
			logger.Info("Waiting for voters to confirm the published OpenBao version", "statefulset", sts.Name)
			return VoterScaleDownWaitForRollout, err
		}
	case continueVoterRollout, checkDeferredVoterInputs:
		// Check the configuration published at the current replica count.
	default:
		return 0, fmt.Errorf("unknown voter scale-down action %d", action)
	}
	content, available, err := m.readPublishedVoterConfig(ctx, cluster, sts, configMapNameForSpec(cluster, spec), render)
	if err != nil || !available {
		logger.Info("Waiting for the mounted voter configuration before replacement", "statefulset", sts.Name)
		return VoterScaleDownWaitForRollout, err
	}
	// OnDelete can leave currentRevision behind after every voter has
	// restarted. Check the live Pods before retiring the startup check.
	finishingRepair := false
	if template.repair != "" && sts.Status.UpdatedReplicas == *sts.Spec.Replicas {
		finishingRepair, err = m.podsUseConfig(ctx, sts)
		if err != nil {
			return VoterScaleDownWaitForRollout, err
		}
	}
	ready, err := checkRollout(content, finishingRepair)
	if err != nil || !ready {
		return VoterScaleDownWaitForRollout, err
	}
	if action == checkDeferredVoterInputs {
		// Matching revisions need no replacement before the Raft checks.
		return VoterScaleDownCheckSafety, nil
	}
	if template.deferred {
		// Activate the published configuration at the original count. The
		// next pass uses the normal repair and Raft checks before any removal.
		err = m.holdVoterTemplate(ctx, cluster, sts, constants.AnnotationVoterTemplateRepair, template.fingerprint)
	} else if finishingRepair {
		// Never select a replacement after skipping its startup checks.
		_, err = m.finishVoterTemplateRepair(ctx, logger, cluster, sts)
	} else {
		_, err = m.reconcilePublishedVoterRollout(ctx, logger, cluster, sts)
	}
	return VoterScaleDownWaitForRollout, err
}

// This path runs before normal configuration publication. Observe the mounted
// bytes before releasing a voter. Recheck a recreated map on the next pass.
func (m *Manager) readPublishedVoterConfig(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, name string, render func() (string, error),
) (string, bool, error) {
	key, ok := mountedConfigKey(sts, name)
	if !ok {
		return "", false, nil
	}
	config := &corev1.ConfigMap{}
	err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, config)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", false, err
	}
	if err == nil {
		if err := resourceownership.RequirePublishedInputOwnerProof("observe voter configuration", config, cluster); err != nil {
			return "", false, err
		}
		if config.DeletionTimestamp != nil {
			return "", false, nil
		}
		if content, found := config.Data[key]; found {
			if computeConfigHash(content) != sts.Spec.Template.Annotations[configHashAnnotation] {
				return "", false, nil
			}
			return content, true, nil
		}
	}
	if render == nil {
		return "", false, nil
	}
	content, err := render()
	if err != nil {
		return "", false, err
	}
	return "", false, m.restoreHeldVoterConfig(ctx, cluster, sts, name, content)
}

func (template voterTemplate) planVoterScaleDown(cluster *api.OpenBaoCluster, spec StatefulSetSpec) voterScaleDownAction {
	if !cluster.Status.Initialized {
		return checkScaleDownSafety
	}
	sts := template.sts
	rolling := portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate
	if !rolling || (!template.hasReplacementHold() && sts.Status.CurrentRevision == sts.Status.UpdateRevision) {
		return template.beforeVoterRemoval(spec, rolling)
	}
	if template.retry != "" || spec.SkipReconciliation || skipVoterRollout(cluster) ||
		cluster.Status.CurrentVersion == "" {
		return waitForVoterPublication
	}
	sameImage := template.image == getContainerImage(cluster, spec.Image)
	if !template.workloadOwnsRollout(cluster) {
		if portworkload.SettledVoterPromotion(cluster, sts) {
			return verifyCurrentVoterImage
		}
		return waitForVoterPublication
	}
	if _, observed := template.publication(cluster); !observed || template.deferred {
		return waitForVoterPublication
	}
	if template.repair == "" && (pendingVersionUpgrade(cluster) || !sameImage) {
		return verifyCurrentVoterImage
	}
	return continueVoterRollout
}

// VoterRevisionsConverged reports whether a fresh StatefulSet observation
// rules out a pending template replacement. It does not establish readiness.
func VoterRevisionsConverged(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.DeletionTimestamp.IsZero() &&
		sts.Status.ObservedGeneration >= sts.Generation && sts.Status.CurrentRevision != "" &&
		sts.Status.CurrentRevision == sts.Status.UpdateRevision && !readVoterTemplate(sts).hasReplacementHold() &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// A deferred template can await publication with matching revisions.
// A missing peer cannot prove a majority of two voters. Check their
// startup inputs before asking Raft to remove one of them.
func (v voterTemplate) beforeVoterRemoval(spec StatefulSetSpec, rolling bool) voterScaleDownAction {
	sts := v.sts
	if rolling && v.deferred && sts.Status.ObservedGeneration < sts.Generation {
		return waitForVoterPublication
	}
	// The count patch bypasses the normal apply that records a legacy UID.
	if !portworkload.CurrentReplicasReady(sts) {
		return checkScaleDownSafety
	}
	if _, stamped := sts.Annotations[constants.AnnotationOpenBaoOwnerUID]; !stamped && !spec.SkipReconciliation &&
		sts.DeletionTimestamp.IsZero() && spec.Replicas < *sts.Spec.Replicas {
		return backfillVoterOwnerUID
	}
	if !rolling || !v.deferred {
		return checkScaleDownSafety
	}
	if sts.Status.CurrentRevision == "" {
		return waitForVoterPublication
	}
	if *sts.Spec.Replicas == 2 {
		return checkDeferredVoterInputs
	}
	return checkScaleDownSafety
}

// FrozenVoterUpgrade identifies an observed upgrade for this generation with
// no replacements released. The caller must still verify the retained voters.
func FrozenVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && readVoterTemplate(sts).frozenUpgrade(cluster)
}

// FrozenVoterPublicationForReadRecovery observes a version change before the
// first voter release. The caller must match the publication to the execution.
func FrozenVoterPublicationForReadRecovery(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet,
) (portworkload.VoterPublication, bool) {
	if cluster == nil || sts == nil || !cluster.Status.Initialized ||
		portworkload.EffectiveStrategy(cluster) != api.UpdateStrategyRollingUpdate {
		return portworkload.VoterPublication{}, false
	}
	v := readVoterTemplate(sts)
	published, ok := v.upgradePublication(cluster)
	if !ok || published.Replicas != portworkload.RollingVoters(cluster, sts) ||
		!v.changesVersion(cluster) || !v.hasDistinctRevisions() || !v.frozenAtCurrentRevision() {
		return portworkload.VoterPublication{}, false
	}
	p := cluster.Status.Upgrade
	if p != nil && (p.StartedAt.IsZero() || p.ExecutionID == "" || p.CurrentPartition != published.Replicas ||
		len(p.CompletedPods) != 0 || p.LastStepDownTime != nil) {
		return portworkload.VoterPublication{}, false
	}
	return published, true
}

func (v voterTemplate) frozenUpgrade(cluster *api.OpenBaoCluster) bool {
	return v.publishedUpgrade(cluster) && (v.version == "" || semver.SameVersion(v.version, cluster.Spec.Version)) &&
		v.observedFrozen(cluster)
}

func (v voterTemplate) observedFrozen(cluster *api.OpenBaoCluster) bool {
	if skipVoterRollout(cluster) || !v.hasDistinctRevisions() || !v.partitionFrozen() {
		return false
	}
	if v.deferred {
		_, observed := v.versionPublication(cluster)
		return observed
	}
	_, observed := v.publication(cluster)
	return observed
}

// Before the first release, only the published version can distinguish a
// mirror change from a frozen upgrade. After a release, check the version
// that OpenBao actually registered on the new image.
func (m *Manager) currentVotersMatchPublication(
	ctx context.Context, template voterTemplate, currentVersion string,
) (bool, error) {
	sts := template.sts
	if sts.Spec.Replicas == nil || currentVersion == "" {
		return false, nil
	}
	firstRelease := semver.SameVersion(template.version, currentVersion) && template.frozenAtCurrentRevision()
	currentImage := ""
	confirmed := false
	for ordinal := range *sts.Spec.Replicas {
		pod, err := m.poolPod(ctx, sts, fmt.Sprintf("%s-%d", sts.Name, ordinal))
		if err != nil || pod == nil {
			return false, err
		}
		image, registered := observedPodImage(sts, pod, currentVersion)
		if image == "" {
			return false, nil
		}
		if template.deferred && (!portworkload.MatchesPromotedVoter(sts, pod) || !portworkload.PodReady(pod)) {
			return false, nil
		}
		switch pod.Labels[appsv1.StatefulSetRevisionLabel] {
		case sts.Status.CurrentRevision:
			if currentImage != "" && image != currentImage {
				return false, nil
			}
			currentImage = image
		case sts.Status.UpdateRevision:
			if firstRelease || image != template.image {
				return false, nil
			}
			if registered && template.ordinalReleased(ordinal) {
				confirmed = true
			}
		default:
			return false, nil
		}
	}
	return currentImage != "" && (currentImage == template.image || firstRelease || confirmed), nil
}

// A missing registration cannot confirm an image change. A conflicting
// registration invalidates the observation even when the image is unchanged.
func observedPodImage(sts *appsv1.StatefulSet, pod *corev1.Pod, currentVersion string) (image string, registered bool) {
	version := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
	if pod.UID == "" || pod.DeletionTimestamp != nil ||
		!resourceownership.IsStatefulSetPod(pod, sts) ||
		(version != "" && !portopenbao.MatchesVersionLabel(version, currentVersion)) {
		return "", false
	}
	return portworkload.OpenBaoContainerImage(&pod.Spec), version != "" && portworkload.PodReady(pod)
}
