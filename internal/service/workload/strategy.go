package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type statefulSetStrategyAction uint8

const (
	preserveStatefulSetStrategy statefulSetStrategyAction = iota
	transitionStatefulSetStrategy
	lockStatefulSetPartition
)

type statefulSetStrategyDecision struct {
	action   statefulSetStrategyAction
	strategy appsv1.StatefulSetUpdateStrategy
}

// Workload patches the partition before it applies the template and replica
// count. Protect the live voters and any new ordinals across both writes.
func fullVoterPartition(cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet) int32 {
	return max(cluster.Spec.Replicas, ptr.Deref(existing.Spec.Replicas, 0))
}

// decideStatefulSetUpdateStrategy selects workload-owned mutations. AdminOps
// advances the rolling partition after it records an upgrade in cluster status.
func decideStatefulSetUpdateStrategy(cluster *openbaov1alpha1.OpenBaoCluster, pool string, existing *appsv1.StatefulSet) statefulSetStrategyDecision {
	if existing == nil || pool != constants.LabelValueOpenBaoWorkloadPoolVoter {
		return statefulSetStrategyDecision{}
	}

	rolling := portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyRollingUpdate
	if rolling && existing.Annotations[constants.AnnotationVoterTemplateRepair] != "" &&
		existing.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return statefulSetStrategyDecision{}
	}
	if rolling && cluster.Status.Upgrade != nil && existing.Annotations[constants.AnnotationVoterRetryHold] != "" &&
		existing.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return statefulSetStrategyDecision{}
	}
	pendingVersionUpgrade := rolling && cluster.Status.Initialized && cluster.Status.Upgrade == nil &&
		cluster.Status.CurrentVersion != "" && !semver.SameVersion(cluster.Status.CurrentVersion, cluster.Spec.Version)
	if pendingVersionUpgrade {
		partition := fullVoterPartition(cluster, existing)
		if current := existing.Spec.UpdateStrategy.RollingUpdate; current != nil &&
			current.Partition != nil && *current.Partition == partition {
			return statefulSetStrategyDecision{}
		}
		return statefulSetStrategyDecision{
			action: lockStatefulSetPartition,
			strategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
			},
		}
	}

	if !rolling {
		if existing.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType &&
			existing.Spec.UpdateStrategy.RollingUpdate == nil {
			return statefulSetStrategyDecision{}
		}
		return statefulSetStrategyDecision{
			action:   transitionStatefulSetStrategy,
			strategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType},
		}
	}
	if existing.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return statefulSetStrategyDecision{}
	}

	partition := int32(0)
	if portworkload.HasDistinctVoterRevisions(existing) {
		// A promoted Blue workload can have a newer template than its healthy
		// OnDelete pods. Keep those pods until the next orchestrated upgrade.
		partition = fullVoterPartition(cluster, existing)
	}
	return statefulSetStrategyDecision{
		action: transitionStatefulSetStrategy,
		strategy: appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
		},
	}
}

func (m *Manager) reconcileStatefulSetUpdateStrategy(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, pool string, existing *appsv1.StatefulSet) error {
	decision := decideStatefulSetUpdateStrategy(cluster, pool, existing)
	if decision.action == preserveStatefulSetStrategy {
		return nil
	}
	if err := resourceownership.RequireOwnerProof("change workload StatefulSet update strategy", existing, cluster); err != nil {
		return err
	}

	operation := fmt.Sprintf("change update strategy on StatefulSet %s/%s", cluster.Namespace, existing.Name)
	if decision.action == lockStatefulSetPartition {
		operation = "lock StatefulSet partition for upgrade"
		logger.Info("Locking StatefulSet rolling partition prior to version upgrade",
			"statefulset", existing.Name, "partition", *decision.strategy.RollingUpdate.Partition,
			"fromVersion", cluster.Status.CurrentVersion, "toVersion", cluster.Spec.Version)
	} else {
		logger.Info("Changing idle StatefulSet update strategy",
			"statefulset", existing.Name, "strategy", decision.strategy.Type)
	}

	// Patch the discriminator and payload together. Typed SSA cannot clear the
	// API-defaulted rollingUpdate payload while switching to OnDelete.
	patched := existing.DeepCopy()
	patched.Spec.UpdateStrategy = decision.strategy
	// Return ownership to BlueGreen in the same write as the strategy.
	// The rolling field manager also owns the marker, so omitting it from
	// the next StatefulSet apply would leave it on the OnDelete template.
	if decision.strategy.Type == appsv1.OnDeleteStatefulSetStrategyType && portworkload.DeferredVoterPromotion(cluster, existing) {
		delete(patched.Annotations, constants.AnnotationVoterRolloutTemplate)
		delete(patched.Annotations, constants.AnnotationVoterPreviousImage)
		delete(patched.Annotations, constants.AnnotationVoterHandoffGeneration)
	}
	// Resizing a rolling partition keeps the original hold until AdminOps
	// releases it or Workload finishes a withdrawn request.
	if existing.Spec.UpdateStrategy.Type != decision.strategy.Type {
		delete(patched.Annotations, constants.AnnotationVoterPrefixHold)
	}
	// Re-observe ownership and strategy after a replacement or concurrent write.
	if err := m.client.Patch(ctx, patched, client.MergeFromWithOptions(existing, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to %s: %w", operation, err)
	}
	return nil
}
