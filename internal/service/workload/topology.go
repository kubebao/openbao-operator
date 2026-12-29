package workload

import (
	"context"
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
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

// Use the publication response as the precondition. Never retry a stale
// request against a different owner, revision or starting count.
func (m *Manager) growPool(ctx context.Context, cluster *api.OpenBaoCluster, before, published *appsv1.StatefulSet, target int32) error {
	if before.UID != published.UID || published.Spec.Replicas == nil || *published.Spec.Replicas != *before.Spec.Replicas {
		return fmt.Errorf("StatefulSet %s changed during publication", before.Name)
	}
	if err := resourceownership.RequireOwnerProof("grow", published, cluster); err != nil {
		return err
	}
	if err := m.checkNewOrdinals(ctx, cluster, published.Name, *published.Spec.Replicas, target); err != nil {
		return err
	}
	if m.checkTopology != nil {
		if err := m.checkTopology(ctx, cluster); err != nil {
			return err
		}
	}
	return PatchReplicas(ctx, m.client, published, target)
}
