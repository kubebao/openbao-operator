package workload

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/go-logr/logr"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// PatchReplicas commits an authorized capacity change against the observed
// StatefulSet. The caller must confirm ownership and membership first.
func PatchReplicas(ctx context.Context, c client.Writer, sts *appsv1.StatefulSet, replicas int32) error {
	if sts.UID == "" || sts.ResourceVersion == "" || !sts.DeletionTimestamp.IsZero() || replicas < 0 {
		return fmt.Errorf("cannot scale StatefulSet %s without a current identity and a valid replica count", sts.Name)
	}
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"uid": string(sts.UID), "resourceVersion": sts.ResourceVersion},
		"spec":     map[string]int32{"replicas": replicas},
	})
	if err != nil {
		return fmt.Errorf("encode StatefulSet replica change: %w", err)
	}
	if err := c.Patch(ctx, sts.DeepCopy(), client.RawPatch(types.MergePatchType, payload), client.FieldOwner(constants.FieldOwnerWorkloadScale)); err != nil {
		return fmt.Errorf("apply StatefulSet replica change: %w", err)
	}
	return nil
}

// GrowServingVoters adds capacity without publishing the pending runtime or
// its configuration. All new ordinals must start on the serving revision.
func (m *Manager) GrowServingVoters(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, spec StatefulSetSpec, config string) error {
	v := readVoterTemplate(sts)
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas >= spec.Replicas || !v.canGrowServingRevision(cluster) {
		return fmt.Errorf("%w: waiting for the serving revision before growth", portworkload.ErrVoterRolloutWaiting)
	}
	// A full partition creates new Pods from currentRevision. The
	// published template might mount a different configuration key.
	_, _, available, err := m.ReadVoterRestartConfig(ctx, cluster, sts, func() (string, error) {
		return config, nil
	})
	if err != nil {
		return err
	}
	// Restore a missing mount even when its absence prevents readiness.
	if !available || !allReplicasCurrentAndReady(sts) || sts.Status.Replicas != *sts.Spec.Replicas {
		return fmt.Errorf("%w: waiting for the serving configuration and ready voters before growth", portworkload.ErrVoterRolloutWaiting)
	}
	if err := m.checkGrowth(ctx, cluster, sts, spec.Replicas); err != nil {
		return err
	}
	// Wait for Kubernetes to observe the new hold before adding voters.
	if v.hasDistinctRevisions() && portworkload.VoterPartition(sts) < spec.Replicas {
		return resourceapply.PatchVoterRollout(ctx, m.client, sts, portworkload.WithPartition(sts, spec.Replicas))
	}
	if err := m.ensurePodDisruptionBudget(ctx, logger, cluster, spec); err != nil {
		return err
	}
	return PatchReplicas(ctx, m.client, sts, spec.Replicas)
}

// A late growth request can arrive after publication but before acceptance.
// A full partition keeps new ordinals on currentRevision too.
func (v voterTemplate) canGrowServingRevision(cluster *api.OpenBaoCluster) bool {
	if skipVoterRollout(cluster) || v.hasReplacementHold() || portworkload.PromotedVotersHeld(cluster, v.sts) {
		return false
	}
	if !v.hasDistinctRevisions() {
		return !v.changesVersion(cluster) && VoterRevisionsConverged(cluster, v.sts)
	}
	_, observed := v.observedSourceGeneration(cluster)
	return observed && v.partitionFrozen() && (v.deferred || v.changesVersion(cluster) || v.singleVoterPrefixHold(cluster))
}

// Use the publication response as the precondition. Never retry a stale
// request against a different owner, revision or starting count.
func (m *Manager) growPool(ctx context.Context, cluster *api.OpenBaoCluster, before, published *appsv1.StatefulSet, target int32) error {
	if before.UID != published.UID || published.Spec.Replicas == nil || *published.Spec.Replicas != *before.Spec.Replicas {
		return fmt.Errorf("StatefulSet %s changed during publication", before.Name)
	}
	if err := m.checkGrowth(ctx, cluster, published, target); err != nil {
		return err
	}
	return PatchReplicas(ctx, m.client, published, target)
}

func (m *Manager) checkGrowth(ctx context.Context, cluster *api.OpenBaoCluster, published *appsv1.StatefulSet, target int32) error {
	if err := resourceownership.RequireOwnerProof("grow", published, cluster); err != nil {
		return err
	}
	if err := m.checkNewOrdinals(ctx, cluster, published.Name, *published.Spec.Replicas, target); err != nil {
		return err
	}
	if m.checkTopology != nil {
		return m.checkTopology(ctx, cluster)
	}
	return nil
}
