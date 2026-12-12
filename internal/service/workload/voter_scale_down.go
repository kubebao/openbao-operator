package workload

import (
	"context"
	"fmt"
	"strconv"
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
	waitForVoterPublication
	continueVoterRollout
	verifyCurrentVoterImage
)

// VoterPublicationReplicas keeps the live count for retry or revalidation.
// A frozen refresh must finish before either pool can remove a peer.
func VoterPublicationReplicas(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, requested int32,
) (replicas int32, refreshOnly bool) {
	if sts == nil || sts.Spec.Replicas == nil {
		return requested, false
	}
	// Validate the withdrawal before either pool can remove a peer, even on
	// a single voter or while Kubernetes is observing the frozen template.
	if voterUpgradeWithdrawalRequested(cluster, sts) || needsFrozenVoterRefresh(cluster, sts) {
		return *sts.Spec.Replicas, true
	}
	if requested <= *sts.Spec.Replicas && voterRetryHeld(cluster, sts) {
		return *sts.Spec.Replicas, false
	}
	return requested, false
}

func needsFrozenVoterRefresh(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if withdrawingFrozenVoterUpgrade(cluster, sts) {
		return true
	}
	// A replica edit or a return to the target after a blocked withdrawal
	// invalidates the source generation. Revalidate at the live count.
	return pendingVersionUpgrade(cluster) && !publishedVersionUpgrade(cluster, sts) &&
		sts.Annotations[constants.AnnotationVoterTemplateVersion] != "" && frozenVoterTarget(cluster, sts) &&
		cluster.Spec.Replicas <= *sts.Spec.Replicas && allReplicasCurrentAndReady(sts)
}

func voterUpgradeWithdrawalRequested(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return !skipVoterRollout(cluster) && voterTemplateChangesVersion(cluster, sts) &&
		semver.SameVersion(cluster.Status.CurrentVersion, cluster.Spec.Version)
}

// Restore the running version only while the partition still protects every voter.
func withdrawingFrozenVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return voterUpgradeWithdrawalRequested(cluster, sts) &&
		observedFrozenVoters(cluster, sts) && cluster.Spec.Replicas <= *sts.Spec.Replicas && allReplicasCurrentAndReady(sts)
}

func voterRetryHeld(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	progress := cluster.Status.Upgrade
	return cluster.Status.Initialized && portworkload.EffectiveStrategy(cluster) == api.UpdateStrategyRollingUpdate &&
		progress != nil && progress.Failure != nil && progress.TargetVersion == cluster.Spec.Version &&
		sts.Annotations[constants.AnnotationVoterRetryHold] == voterRetryHoldValue &&
		sts.Annotations[constants.AnnotationVoterTemplateRepair] == "" &&
		sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType && sts.DeletionTimestamp == nil &&
		resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// ReconcileVoterRolloutBeforeScaleDown reports whether to defer a requested
// decrement. Finish an ordinary rollout at its published size before preparing
// a peer removal. The rollout guard requires all published voters in Raft.
func (m *Manager) ReconcileVoterRolloutBeforeScaleDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet,
	render func() (string, error),
) (deferred bool, err error) {
	action := planVoterScaleDown(cluster, spec, sts)
	switch action {
	case checkScaleDownSafety:
		return false, nil
	case waitForVoterPublication:
		logger.Info("Waiting for the published voter template before scale down", "statefulset", sts.Name)
		return true, nil
	case verifyCurrentVoterImage:
		matches, err := m.currentVotersMatchPublication(ctx, sts, cluster.Status.CurrentVersion)
		if err != nil || !matches {
			logger.Info("Waiting for voters to confirm the published OpenBao version", "statefulset", sts.Name)
			return true, err
		}
	case continueVoterRollout:
		// Continue the published template under its existing rollout strategy.
	default:
		return true, fmt.Errorf("unknown voter scale-down action %d", action)
	}
	available, err := m.publishedVoterConfigAvailable(ctx, cluster, sts, configMapNameForSpec(cluster, spec), render)
	if err != nil || !available {
		logger.Info("Waiting for the mounted voter configuration before replacement", "statefulset", sts.Name)
		return true, err
	}
	_, err = m.reconcilePublishedVoterRollout(ctx, logger, cluster, sts)
	return true, err
}

// This path runs before normal configuration publication. Observe the mounted
// bytes before releasing a voter. Recheck a recreated map on the next pass.
func (m *Manager) publishedVoterConfigAvailable(
	ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, name string, render func() (string, error),
) (bool, error) {
	volume, ok := statefulSetVolume(sts, configVolumeName)
	if !ok || volume.ConfigMap == nil || volume.ConfigMap.Name != name {
		return false, nil
	}
	config := &corev1.ConfigMap{}
	err := m.reader.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, config)
	if apierrors.IsNotFound(err) {
		content, err := render()
		if err != nil {
			return false, err
		}
		return false, m.restoreHeldVoterConfig(ctx, cluster, sts, name, content)
	}
	if err != nil {
		return false, err
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("observe voter configuration", config, cluster,
		api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return false, err
	}
	content, ok := config.Data[configFileName]
	hash := sts.Spec.Template.Annotations[configHashAnnotation]
	return ok && config.DeletionTimestamp == nil && computeConfigHash(content) == hash, nil
}

func planVoterScaleDown(
	cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet,
) voterScaleDownAction {
	if !cluster.Status.Initialized || portworkload.EffectiveStrategy(cluster) != api.UpdateStrategyRollingUpdate {
		return checkScaleDownSafety
	}
	if sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return waitForVoterPublication
	}
	// A repair owns its OnDelete hold until it has checked every replacement
	// and restored RollingUpdate, even if the revisions already match.
	repair := sts.Annotations[constants.AnnotationVoterTemplateRepair]
	if repair == "" && sts.Status.CurrentRevision == sts.Status.UpdateRevision {
		return checkScaleDownSafety
	}
	if publishedVersionUpgrade(cluster, sts) {
		if !spec.SkipReconciliation && FrozenVoterUpgrade(cluster, sts) &&
			sts.Annotations[constants.AnnotationResolvedMainImage] == getContainerImage(cluster, spec.Image) {
			return checkScaleDownSafety
		}
		return waitForVoterPublication
	}
	if skipVoterRollout(cluster) || cluster.Status.CurrentVersion == "" ||
		spec.SkipReconciliation || !observedVoterPublication(cluster, sts) {
		return waitForVoterPublication
	}
	if voterTemplateChangesVersion(cluster, sts) {
		return waitForVoterPublication
	}
	if repair != "" {
		return continueVoterRollout
	}
	if pendingVersionUpgrade(cluster) ||
		sts.Annotations[constants.AnnotationResolvedMainImage] != getContainerImage(cluster, spec.Image) {
		return verifyCurrentVoterImage
	}
	return continueVoterRollout
}

// FrozenVoterUpgrade identifies an observed upgrade for this generation with
// no replacements released. The caller must still verify the retained voters.
func FrozenVoterUpgrade(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return publishedVersionUpgrade(cluster, sts) && frozenVoterTarget(cluster, sts)
}

func frozenVoterTarget(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	version := sts.Annotations[constants.AnnotationVoterTemplateVersion]
	return (version == "" || semver.SameVersion(version, cluster.Spec.Version)) && observedFrozenVoters(cluster, sts)
}

func observedFrozenVoters(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return !skipVoterRollout(cluster) &&
		sts.Name == portworkload.StableVoterStatefulSetName(cluster) && sts.Spec.Replicas != nil &&
		sts.Status.CurrentRevision != sts.Status.UpdateRevision && voterPartitionFrozen(sts) &&
		observedVoterPublication(cluster, sts)
}

func observedVoterPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts.DeletionTimestamp != nil || sts.Status.ObservedGeneration < sts.Generation ||
		sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return false
	}
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || strings.HasPrefix(marker, deferredVoterTemplate) || sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return false
	}
	if repair := sts.Annotations[constants.AnnotationVoterTemplateRepair]; repair != "" {
		if repair != marker || sts.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
			return false
		}
	} else if sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		return false
	}
	generation, err := strconv.ParseInt(sts.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || generation < 1 || generation > cluster.Generation {
		return false
	}
	image := sts.Annotations[constants.AnnotationResolvedMainImage]
	return image != "" && openBaoContainerImage(sts.Spec.Template.Spec.Containers) == image
}

// Before the first release, only the published version can distinguish a
// mirror change from a frozen upgrade. After a release, check the version
// that OpenBao actually registered on the new image.
func (m *Manager) currentVotersMatchPublication(
	ctx context.Context, sts *appsv1.StatefulSet, currentVersion string,
) (bool, error) {
	if sts.Spec.Replicas == nil || currentVersion == "" {
		return false, nil
	}
	published := sts.Annotations[constants.AnnotationResolvedMainImage]
	rolling := sts.Spec.UpdateStrategy.RollingUpdate
	firstRelease := semver.SameVersion(sts.Annotations[constants.AnnotationVoterTemplateVersion], currentVersion) &&
		votersFrozenAtCurrentRevision(sts)
	currentImage := ""
	confirmed := false
	for ordinal := range *sts.Spec.Replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		if err := m.reader.Get(ctx, key, pod); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		image, registered := observedPodImage(sts, pod, currentVersion)
		if image == "" {
			return false, nil
		}
		switch pod.Labels[appsv1.StatefulSetRevisionLabel] {
		case sts.Status.CurrentRevision:
			if currentImage != "" && image != currentImage {
				return false, nil
			}
			currentImage = image
		case sts.Status.UpdateRevision:
			if firstRelease || image != published {
				return false, nil
			}
			if registered && rolling != nil && rolling.Partition != nil && ordinal >= *rolling.Partition {
				confirmed = true
			}
		default:
			return false, nil
		}
	}
	return currentImage != "" && (currentImage == published || firstRelease || confirmed), nil
}

// A missing registration cannot confirm an image change. A conflicting
// registration invalidates the observation even when the image is unchanged.
func observedPodImage(sts *appsv1.StatefulSet, pod *corev1.Pod, currentVersion string) (image string, registered bool) {
	version := strings.TrimSpace(pod.Labels[portopenbao.LabelVersion])
	if pod.UID == "" || pod.DeletionTimestamp != nil ||
		!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
		(version != "" && !semver.SameVersion(version, currentVersion)) {
		return "", false
	}
	return openBaoContainerImage(pod.Spec.Containers), version != "" && isPodReady(pod)
}

func openBaoContainerImage(containers []corev1.Container) string {
	for _, container := range containers {
		if container.Name == constants.ContainerBao {
			return container.Image
		}
	}
	return ""
}
