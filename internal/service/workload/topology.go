package workload

import (
	"context"
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	if err := c.Patch(ctx, sts.DeepCopy(), client.RawPatch(types.MergePatchType, payload)); err != nil {
		return fmt.Errorf("apply StatefulSet replica change: %w", err)
	}
	return nil
}
