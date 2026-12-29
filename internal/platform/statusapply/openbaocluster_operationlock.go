package statusapply

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// OpenBaoClusterOperationLockStatusMutator updates operation lock status fields
// and the backup reservation together before the optimistic status patch.
type OpenBaoClusterOperationLockStatusMutator func(*openbaov1alpha1.OpenBaoCluster) error

// MutateAndPatchOpenBaoClusterOperationLockStatusWithReader updates the lock
// plane with a fresh read and an optimistic status patch. A resource-version
// conflict repeats the fresh read and mutation before another patch attempt.
func MutateAndPatchOpenBaoClusterOperationLockStatusWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	key types.NamespacedName,
	mutate OpenBaoClusterOperationLockStatusMutator,
) (*openbaov1alpha1.OpenBaoCluster, error) {
	if c == nil {
		return nil, fmt.Errorf("client is required")
	}
	if key.Name == "" {
		return nil, fmt.Errorf("cluster name is required")
	}
	if mutate == nil {
		return nil, fmt.Errorf("mutate function is required")
	}
	if reader == nil {
		reader = c
	}

	var updated *openbaov1alpha1.OpenBaoCluster
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &openbaov1alpha1.OpenBaoCluster{}
		if err := reader.Get(ctx, key, current); err != nil {
			return fmt.Errorf(
				"failed to get cluster %s/%s before operation lock status patch: %w",
				key.Namespace,
				key.Name,
				err,
			)
		}

		desired := current.DeepCopy()
		if err := mutate(desired); err != nil {
			return err
		}
		base := operationLockStatusPatchObject(current)
		patchTarget := operationLockStatusPatchObject(desired)
		if equality.Semantic.DeepEqual(base.Status, patchTarget.Status) {
			updated = current
			return nil
		}

		patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
		data, err := patch.Data(patchTarget)
		if err != nil {
			return fmt.Errorf("encode operation ownership: %w", err)
		}
		// Decode into an empty status. An omitted response field must not
		// inherit its requested value from the object passed to Patch.
		patchTarget.Status = openbaov1alpha1.OpenBaoClusterStatus{}
		if err := c.Status().Patch(ctx, patchTarget, client.RawPatch(patch.Type(), data)); err != nil {
			return err
		}
		if err := confirmReservation(desired, patchTarget); err != nil {
			return err
		}
		updated = patchTarget
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to mutate operation lock status for cluster %s/%s: %w", key.Namespace, key.Name, err)
	}

	return updated, nil
}

func confirmReservation(desired, patchTarget *openbaov1alpha1.OpenBaoCluster) error {
	// A server with the preceding CRD can prune the reservation. Do not
	// submit a Job until the response confirms durable submission intent.
	if !equality.Semantic.DeepEqual(backupState(desired), backupState(patchTarget)) {
		return fmt.Errorf("backup checkpoint was not persisted. Check the installed OpenBaoCluster CRD")
	}
	lock, stored := desired.Status.OperationLock, patchTarget.Status.OperationLock
	if lock != nil && lock.RequestUID != "" && (stored == nil || stored.RequestUID != lock.RequestUID) {
		return fmt.Errorf("operation request UID was not persisted. Check the installed OpenBaoCluster CRD")
	}
	return nil
}

func backupState(cluster *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.BackupOperationState {
	if state := cluster.Status.ControllerState; state != nil {
		return state.Backup
	}
	return nil
}

func operationLockStatusPatchObject(cluster *openbaov1alpha1.OpenBaoCluster) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openbaov1alpha1.GroupVersion.String(),
			Kind:       "OpenBaoCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name,
			Namespace:       cluster.Namespace,
			ResourceVersion: cluster.ResourceVersion,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			OperationLock: cluster.Status.OperationLock.DeepCopy(),
			// Project both sides, even on release. The patch can delete the
			// backup field without replacing other recovery checkpoints.
			ControllerState: &openbaov1alpha1.ClusterControllerState{Backup: backupState(cluster).DeepCopy()},
		},
	}
}
