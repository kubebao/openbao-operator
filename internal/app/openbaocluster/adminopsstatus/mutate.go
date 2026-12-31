package adminopsstatus

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/statusapply"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

// NewMutator binds the shared AdminOps status writer to its Kubernetes reader
// and client. Use an uncached APIReader for immediate read-back visibility.
func NewMutator(reader client.Reader, c client.Client) adminops.StatusMutator {
	return func(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, mutate func(*openbaov1alpha1.OpenBaoCluster) error, ownership adminops.OwnershipPolicy) error {
		return MutateWithReader(ctx, reader, c, cluster, mutate, ownership)
	}
}

// MutateWithReader writes AdminOps status and syncs its fields and resource
// version from the read-back result. On error, cluster is unchanged, even if the write
// succeeded and only the read-back failed.
func MutateWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	cluster *openbaov1alpha1.OpenBaoCluster,
	mutate func(obj *openbaov1alpha1.OpenBaoCluster) error,
	ownership adminops.OwnershipPolicy,
) error {
	if cluster == nil {
		return nil
	}
	if mutate == nil {
		return fmt.Errorf("mutate function is required")
	}
	applyAdminOps := func(forceOwnership bool) (*openbaov1alpha1.OpenBaoCluster, statusapply.WriteOutcome, error) {
		return statusapply.MutateAndApplyOpenBaoClusterAdminOpsStatusWithReader(ctx, reader, c, cluster, mutate, statusapply.OpenBaoClusterAdminOpsStatusApplyOptions{
			ForceOwnership: forceOwnership,
		})
	}

	var updated *openbaov1alpha1.OpenBaoCluster
	var outcome statusapply.WriteOutcome
	var err error
	switch ownership {
	case adminops.RespectOwnership, adminops.ForceOwnership, adminops.ForceOwnershipOnConflict:
		updated, outcome, err = applyAdminOps(ownership == adminops.ForceOwnership)
		if outcome == statusapply.NotWritten && apierrors.IsConflict(err) && ownership == adminops.ForceOwnershipOnConflict {
			updated, outcome, err = applyAdminOps(true)
		}
	case adminops.PatchUpgradeCheckpoint:
		updated, outcome, err = statusapply.MutateAndPatchUpgradeCheckpointWithReader(ctx, reader, c, cluster, mutate)
	default:
		return fmt.Errorf("unsupported adminops ownership policy %d", ownership)
	}
	if err != nil {
		if outcome == statusapply.WriteAccepted {
			return fmt.Errorf("%w: %w", adminops.ErrStatusReadBack, err)
		}
		if outcome == statusapply.WriteUnconfirmed {
			err = fmt.Errorf("%w: %w", adminops.ErrStatusWriteUnconfirmed, err)
		}
		return fmt.Errorf("failed to apply adminops status for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	cluster.ResourceVersion = updated.ResourceVersion
	cluster.Status.CurrentVersion = updated.Status.CurrentVersion
	cluster.Status.AcceptedUpgradeStrategy = updated.Status.AcceptedUpgradeStrategy
	cluster.Status.ControllerState = updated.Status.ControllerState
	cluster.Status.LastUpgrade = updated.Status.LastUpgrade
	cluster.Status.Upgrade = updated.Status.Upgrade
	cluster.Status.UpgradeRequests = updated.Status.UpgradeRequests
	cluster.Status.Backup = updated.Status.Backup
	cluster.Status.Restore = updated.Status.Restore
	cluster.Status.BlueGreen = updated.Status.BlueGreen
	cluster.Status.BreakGlass = updated.Status.BreakGlass
	cluster.Status.AdminOps = updated.Status.AdminOps
	return nil
}
