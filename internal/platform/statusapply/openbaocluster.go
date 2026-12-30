package statusapply

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// OpenBaoClusterAdminOpsStatusApplyOptions configures adminops status SSA.
type OpenBaoClusterAdminOpsStatusApplyOptions struct {
	ForceOwnership bool
}

// ApplyOpenBaoClusterAdminOpsStatus applies the full adminops-owned status plane.
//
// All writers sharing the AdminOps field manager must apply the full plane, not
// disjoint subsets, otherwise later applies can clear fields omitted by earlier
// applies from the same manager.
func ApplyOpenBaoClusterAdminOpsStatus(
	ctx context.Context,
	c client.Client,
	cluster *openbaov1alpha1.OpenBaoCluster,
	opts OpenBaoClusterAdminOpsStatusApplyOptions,
) error {
	if cluster == nil {
		return fmt.Errorf("cluster is required")
	}

	status := openbaov1alpha1.OpenBaoClusterStatus{
		Backup:   cluster.Status.Backup,
		Restore:  cluster.Status.Restore,
		AdminOps: cluster.Status.AdminOps,
	}
	copyUpgradeStatus(&status, &cluster.Status)
	applyConfig, err := ToApplyConfiguration(&openbaov1alpha1.OpenBaoCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openbaov1alpha1.GroupVersion.String(),
			Kind:       "OpenBaoCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name,
			Namespace:       cluster.Namespace,
			ResourceVersion: cluster.ResourceVersion,
		},
		Status: status,
	}, c)
	if err != nil {
		return fmt.Errorf("failed to convert cluster to ApplyConfiguration: %w", err)
	}

	applyOpts := []client.SubResourceApplyOption{
		client.FieldOwner(constants.FieldOwnerAdminOpsStatus),
	}
	if opts.ForceOwnership {
		applyOpts = append(applyOpts, client.ForceOwnership)
	}

	return c.Status().Apply(ctx, applyConfig, applyOpts...)
}

// copyUpgradeStatus limits upgrade writes to the workflow and its public
// result. Backup, the installed workload and the lock have separate writers.
func copyUpgradeStatus(dst, src *openbaov1alpha1.OpenBaoClusterStatus) {
	dst.CurrentVersion = src.CurrentVersion
	dst.AcceptedUpgradeStrategy = src.AcceptedUpgradeStrategy
	dst.Operations = src.Operations
	dst.Upgrade = src.Upgrade
	dst.UpgradeRequests = src.UpgradeRequests
	dst.BlueGreen = src.BlueGreen
	dst.BreakGlass = src.BreakGlass
	dst.SetRollingPreparation(src.RollingPreparation())
	dst.SetServingVoters(src.ServingVoters())
	if dst.ControllerState != nil {
		dst.ControllerState.RolledBackRevision = ""
	}
	if state := src.ControllerState; state != nil && state.RolledBackRevision != "" {
		if dst.ControllerState == nil {
			dst.ControllerState = &openbaov1alpha1.ClusterControllerState{}
		}
		dst.ControllerState.RolledBackRevision = state.RolledBackRevision
	}
}
