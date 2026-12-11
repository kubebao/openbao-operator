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
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type voterScaleDownAction uint8

const (
	checkScaleDownSafety voterScaleDownAction = iota
	waitForVoterPublication
	continueVoterRollout
	verifyCurrentVoterImage
)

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
		matches, err := m.currentVotersMatchPublication(ctx, sts)
		if err != nil || !matches {
			logger.Info("Waiting for the published image to match the current voters", "statefulset", sts.Name)
			return true, err
		}
	case continueVoterRollout:
		// The requested image still matches the published template.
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
	if sts.Status.CurrentRevision == sts.Status.UpdateRevision {
		return checkScaleDownSafety
	}
	// A published version change remains frozen while its prepared scale
	// steps finish. Only AdminOps may release that template.
	if publishedVersionUpgrade(cluster, sts) {
		return checkScaleDownSafety
	}
	if skipVoterRollout(cluster) || cluster.Status.CurrentVersion == "" ||
		spec.SkipReconciliation || !observedVoterPublication(cluster, sts) {
		return waitForVoterPublication
	}
	if pendingVersionUpgrade(cluster) ||
		sts.Annotations[constants.AnnotationResolvedMainImage] != getContainerImage(cluster, spec.Image) {
		return verifyCurrentVoterImage
	}
	return continueVoterRollout
}

func observedVoterPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	if sts.DeletionTimestamp != nil || sts.Status.ObservedGeneration < sts.Generation ||
		sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return false
	}
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || strings.HasPrefix(marker, deferredVoterTemplate) ||
		sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" ||
		sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return false
	}
	generation, err := strconv.ParseInt(sts.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || generation < 1 || generation > cluster.Generation {
		return false
	}
	return usesVoterImage(sts.Spec.Template.Spec.Containers, sts.Annotations[constants.AnnotationResolvedMainImage])
}

// A later image request cannot tell us whether the published template is a
// frozen upgrade. Require a live current-revision voter and the same OpenBao
// image on both sides of the rollout before releasing another voter.
func (m *Manager) currentVotersMatchPublication(ctx context.Context, sts *appsv1.StatefulSet) (bool, error) {
	if sts.Spec.Replicas == nil {
		return false, nil
	}
	foundCurrent := false
	for ordinal := range *sts.Spec.Replicas {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		if err := m.reader.Get(ctx, key, pod); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if pod.UID == "" || pod.DeletionTimestamp != nil ||
			!resourceownership.HasExactControllerOwnerReference(pod, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
			!usesVoterImage(pod.Spec.Containers, sts.Annotations[constants.AnnotationResolvedMainImage]) {
			return false, nil
		}
		switch pod.Labels[appsv1.StatefulSetRevisionLabel] {
		case sts.Status.CurrentRevision:
			foundCurrent = true
		case sts.Status.UpdateRevision:
		default:
			return false, nil
		}
	}
	return foundCurrent, nil
}

func usesVoterImage(containers []corev1.Container, image string) bool {
	for _, container := range containers {
		if container.Name == constants.ContainerBao {
			return image != "" && container.Image == image
		}
	}
	return false
}
