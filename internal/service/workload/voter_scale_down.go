package workload

import (
	"cmp"
	"context"
	"errors"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"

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
	CheckVoterImages
)

// RefreshOnly requires an observation at the published count before either
// pool changes size. A withdrawal restores the serving version.
func (v VoterChange) RefreshOnly() bool {
	return v.Action == WithdrawVoterUpgrade || v.Action == RefreshVoterUpgrade
}

func (v VoterChange) Upgrade() bool {
	return v.Action == PrepareVoterUpgrade || v.Action == RefreshVoterUpgrade
}

// PreparingUpgrade holds publication while identifying the serving
// image, growing the serving population or preparing the upgrade itself.
func (v VoterChange) PreparingUpgrade() bool {
	return v.Upgrade() || v.Action == GrowServingVoters || v.Action == CheckVoterImages
}

// AssessVoters checks running images only for a same-version template
// already published by this generation. An older controller can leave
// either a locked image change or an ordinary configuration rollout.
func (m *Manager) AssessVoters(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec) (VoterChange, error) {
	change := assessVoters(cluster, sts, spec)
	if change.Action != CheckVoterImages {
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
		return change, nil
	}
}

func assessVoters(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec) VoterChange {
	request := VoterChange{Replicas: spec.Replicas, Action: ReconcileVoters}
	if sts == nil || sts.Spec.Replicas == nil || spec.SkipReconciliation {
		return request
	}
	v := readVoterTemplate(sts)
	// A failed attempt can still need all of its voters for repair.
	// An edit cannot add ordinals to the retry checkpoint.
	if v.retainFailedPopulation(cluster, spec.Replicas) {
		return VoterChange{Replicas: *sts.Spec.Replicas}
	}
	if skipVoterRollout(cluster) {
		return request
	}
	image := getContainerImage(cluster, spec.Image)
	action := v.versionAction(cluster, image)
	sameImage := image == portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec)
	switch {
	case action == WithdrawVoterUpgrade:
		return VoterChange{Replicas: *sts.Spec.Replicas, Action: action}
	case sameImage && v.currentGeneration(cluster) && !v.hasReplacementHold() &&
		portworkload.SameServerVersion(cluster) && portworkload.NeedsVoterImageCheck(cluster, sts):
		return VoterChange{Replicas: *sts.Spec.Replicas, Action: CheckVoterImages}
	case action == PrepareVoterUpgrade,
		!sameImage && portworkload.VersionPrefixDiffers(cluster),
		legacyVoterDigest(cluster, sts, image) != "":
		return v.assessUpgrade(cluster, spec)
	default:
		return request
	}
}

func (v voterTemplate) assessUpgrade(cluster *api.OpenBaoCluster, spec StatefulSetSpec) VoterChange {
	current := *v.sts.Spec.Replicas
	switch {
	case v.workloadOwnsRollout(cluster) && (v.hasDistinctRevisions() || v.hasReplacementHold()):
		return VoterChange{Replicas: current, Action: FinishVoterRollout}
	case spec.Replicas > current && portworkload.RollingVoters(cluster, v.sts) > current:
		// Grow first only when the retained revision can join the serving pool.
		return VoterChange{Replicas: spec.Replicas, Action: GrowServingVoters}
	case v.staleUpgrade(cluster):
		return VoterChange{Replicas: current, Action: RefreshVoterUpgrade}
	default:
		return VoterChange{Replicas: current, Action: PrepareVoterUpgrade}
	}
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
	sameTarget := pendingVersionUpgrade(cluster) && v.version != "" && semver.SameVersion(v.version, cluster.Spec.Version)
	return !v.currentGeneration(cluster) && (sameTarget || v.heldPrefixImage(cluster)) &&
		v.observedFrozen(cluster) && portworkload.CurrentReplicasReady(v.sts)
}

func (v voterTemplate) withdrawalRequested(cluster *api.OpenBaoCluster, image string) bool {
	return !skipVoterRollout(cluster) && v.versionAction(cluster, image) == WithdrawVoterUpgrade
}

// Both callers exclude paused and active upgrades. A return to the serving
// version can withdraw an earlier target, even after another replica edit.
func (v voterTemplate) versionAction(cluster *api.OpenBaoCluster, image string) VoterAction {
	switch {
	case pendingVersionUpgrade(cluster):
		return PrepareVoterUpgrade
	case v.heldPrefixImage(cluster), v.singleVoterPrefixHold(cluster):
		// Only the original image withdraws a legacy digest change.
		source := v.sts.Annotations[constants.AnnotationVoterDigestSource]
		if (source != "" && image == source) || (source == "" && cluster.Spec.Version != v.version) {
			return WithdrawVoterUpgrade
		}
		return PrepareVoterUpgrade
	case v.changesVersion(cluster):
		return WithdrawVoterUpgrade
	default:
		return ReconcileVoters
	}
}

// A withdrawal needs either the original fingerprint or the protected
// single-voter publication. Neither proof permits activation.
func (v voterTemplate) canWithdrawVoters(cluster *api.OpenBaoCluster) bool {
	if v.marker != "" {
		return v.observedFrozen(cluster) && portworkload.CurrentReplicasReady(v.sts)
	}
	source, ok := v.observedSourceGeneration(cluster)
	return ok && source < cluster.Generation && v.repair == "" && v.hasDistinctRevisions() && v.frozenAtCurrentRevision()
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
	case verifyCurrentVoterImage:
		if err := m.checkVoterImages(ctx, template, cluster.Status.CurrentVersion); err != nil {
			logger.Info("Waiting for voters to confirm the published OpenBao version", "statefulset", sts.Name)
			if errors.Is(err, portworkload.ErrVoterTemplateRolloutPending) {
				err = nil
			}
			return VoterScaleDownWaitForRollout, err
		}
	case continueVoterRollout, checkDeferredVoterInputs:
		// Check the configuration published at the current replica count.
	default:
		logger.Info("Waiting for the published voter template before scale down", "statefulset", sts.Name)
		return VoterScaleDownWaitForRollout, nil
	}
	content, available, err := m.readMountedConfig(ctx, cluster, sts, configMapNameForSpec(cluster, spec), render)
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
	if ready, err := checkRollout(content, finishingRepair); err != nil || !ready {
		return VoterScaleDownWaitForRollout, err
	}
	return m.resumeVotersBeforeRemoval(ctx, logger, cluster, template, action, finishingRepair)
}

func (m *Manager) resumeVotersBeforeRemoval(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, template voterTemplate, action voterScaleDownAction, finishingRepair bool,
) (VoterScaleDownResult, error) {
	var err error
	switch {
	case action == checkDeferredVoterInputs:
		// Matching revisions need no replacement before the Raft checks.
		return VoterScaleDownCheckSafety, nil
	case template.deferred:
		// Activate the published configuration at the original count.
		err = m.holdVoterTemplate(ctx, cluster, template.sts, constants.AnnotationVoterTemplateRepair, template.fingerprint)
	case finishingRepair:
		// Never select a replacement after skipping its startup checks.
		_, err = m.finishVoterTemplateRepair(ctx, logger, cluster, template.sts)
	default:
		_, err = m.reconcilePublishedVoterRollout(ctx, logger, cluster, template.sts)
	}
	return VoterScaleDownWaitForRollout, err
}

func (v voterTemplate) planVoterScaleDown(cluster *api.OpenBaoCluster, spec StatefulSetSpec) voterScaleDownAction {
	if !cluster.Status.Initialized {
		return checkScaleDownSafety
	}
	sts := v.sts
	rolling := portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate
	if !rolling || v.matchingRevisionsWithoutHold() {
		return v.beforeVoterRemoval(spec, rolling)
	}
	if spec.SkipReconciliation || skipVoterRollout(cluster) || cluster.Status.CurrentVersion == "" {
		return waitForVoterPublication
	}
	if v.deferred {
		if portworkload.SettledVoterPromotion(cluster, sts) {
			return verifyCurrentVoterImage
		}
		return waitForVoterPublication
	}
	if _, observed := v.publication(cluster); !observed || !v.workloadOwnsRollout(cluster) {
		return waitForVoterPublication
	}
	if v.repair == "" && (pendingVersionUpgrade(cluster) || v.image != getContainerImage(cluster, spec.Image)) {
		return verifyCurrentVoterImage
	}
	return continueVoterRollout
}

// VoterRevisionsConverged reports whether a fresh StatefulSet observation
// rules out a pending template replacement. It does not establish readiness.
func VoterRevisionsConverged(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.DeletionTimestamp.IsZero() &&
		sts.Status.ObservedGeneration >= sts.Generation && sts.Status.CurrentRevision != "" &&
		readVoterTemplate(sts).matchingRevisionsWithoutHold() &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

func (v voterTemplate) matchingRevisionsWithoutHold() bool {
	return !v.hasReplacementHold() && v.sts.Status.CurrentRevision == v.sts.Status.UpdateRevision
}

// A deferred template can await publication with matching revisions.
// A missing peer cannot prove a majority of two voters. Check their
// startup inputs before asking Raft to remove one of them.
func (v voterTemplate) beforeVoterRemoval(spec StatefulSetSpec, rolling bool) voterScaleDownAction {
	sts := v.sts
	deferred := rolling && v.deferred
	if deferred && sts.Status.ObservedGeneration < sts.Generation {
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
	if deferred && sts.Status.CurrentRevision == "" {
		return waitForVoterPublication
	}
	if deferred && *sts.Spec.Replicas == 2 {
		return checkDeferredVoterInputs
	}
	return checkScaleDownSafety
}

// FrozenVoterUpgrade identifies an observed upgrade for this generation with
// no replacements released. The caller must still verify the retained voters.
func FrozenVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts == nil {
		return false
	}
	v := readVoterTemplate(sts)
	return v.publishedUpgrade(cluster) && (v.version == "" || semver.SameVersion(v.version, cluster.Spec.Version)) &&
		v.observedFrozen(cluster)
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
	if !ok || !v.changesVersion(cluster) || !v.hasDistinctRevisions() || !v.frozenAtCurrentRevision() ||
		published.Replicas != portworkload.RollingVoters(cluster, sts) || !beforeFirstVoterRelease(cluster.Status.Upgrade, published.Replicas) {
		return portworkload.VoterPublication{}, false
	}
	return published, true
}

// A partition alone cannot prove that a running upgrade has never released a voter.
func beforeFirstVoterRelease(p *api.UpgradeProgress, replicas int32) bool {
	return p == nil || (!p.StartedAt.IsZero() && p.ExecutionID != "" && p.CurrentPartition == replicas &&
		len(p.CompletedPods) == 0 && p.LastStepDownTime == nil)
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
func (m *Manager) checkVoterImages(ctx context.Context, template voterTemplate, currentVersion string) error {
	sts := template.sts
	if template.deferred {
		// A promotion retains every voter on the same recorded image.
		_, err := m.currentPodsOnImage(ctx, sts, portworkload.PromotedVoterImage(sts), currentVersion, false)
		return err
	}
	firstRelease := semver.SameVersion(template.version, currentVersion) && template.frozenAtCurrentRevision()
	currentImage := ""
	sameVersion := firstRelease
	err := m.checkPoolPods(ctx, sts, func(ordinal int32, pod *corev1.Pod) bool {
		image, registered := observedPodImage(sts, pod, currentVersion)
		if image == "" {
			return false
		}
		switch pod.Labels[appsv1.StatefulSetRevisionLabel] {
		case sts.Status.CurrentRevision:
			currentImage = cmp.Or(currentImage, image)
			return image == currentImage
		case sts.Status.UpdateRevision:
			if firstRelease || image != template.image {
				return false
			}
			sameVersion = sameVersion || registered && template.ordinalReleased(ordinal)
			return true
		default:
			return false
		}
	})
	if err == nil && (currentImage == "" || (currentImage != template.image && !sameVersion)) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	return err
}
