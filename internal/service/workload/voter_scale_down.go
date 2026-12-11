package workload

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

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
)

// ReconcileVoterRolloutBeforeScaleDown reports whether to defer a requested
// decrement. Finish an ordinary rollout at its published size before preparing
// a peer removal. The rollout guard requires all published voters in Raft.
func (m *Manager) ReconcileVoterRolloutBeforeScaleDown(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet,
) (deferred bool, err error) {
	switch planVoterScaleDown(cluster, spec, sts) {
	case checkScaleDownSafety:
		return false, nil
	case continueVoterRollout:
		_, err := m.reconcilePublishedVoterRollout(ctx, logger, cluster, sts)
		return true, err
	default:
		logger.Info("Waiting for the published voter template before scale down", "statefulset", sts.Name)
		return true, nil
	}
}

func planVoterScaleDown(cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet) voterScaleDownAction {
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
	if skipVoterRollout(cluster) || pendingVersionUpgrade(cluster) || cluster.Status.CurrentVersion == "" ||
		spec.SkipReconciliation || !ordinaryVoterPublication(cluster, spec, sts) {
		return waitForVoterPublication
	}
	return continueVoterRollout
}

// A newer cluster generation can request fewer replicas. It cannot authorize
// the release of a different image, a deferred template or an OnDelete repair.
func ordinaryVoterPublication(cluster *api.OpenBaoCluster, spec StatefulSetSpec, sts *appsv1.StatefulSet) bool {
	if sts.DeletionTimestamp != nil || sts.Status.ObservedGeneration < sts.Generation ||
		sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, api.GroupVersion.WithKind("OpenBaoCluster")) {
		return false
	}
	marker := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	if marker == "" || strings.HasPrefix(marker, deferredVoterTemplate) ||
		sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		sts.Annotations[constants.AnnotationVoterTemplateRepair] != "" || sts.Annotations[constants.AnnotationVoterRetryHold] != "" {
		return false
	}
	generation, err := strconv.ParseInt(sts.Annotations[constants.AnnotationClusterGeneration], 10, 64)
	if err != nil || generation < 1 || generation > cluster.Generation {
		return false
	}
	image := getContainerImage(cluster, spec.Image)
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name == constants.ContainerBao {
			return container.Image == image && sts.Annotations[constants.AnnotationResolvedMainImage] == image
		}
	}
	return false
}
