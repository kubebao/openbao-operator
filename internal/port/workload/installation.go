package workload

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// RepairAllowed reports whether the operator can maintain existing inputs
// while a proposed change is blocked. Restore owns its own recovery.
func RepairAllowed(cluster *api.OpenBaoCluster) bool {
	return cluster.UID != "" && cluster.Status.Initialized && cluster.DeletionTimestamp == nil && !cluster.Spec.Paused &&
		cluster.Annotations[constants.AnnotationRestoreHold] == "" &&
		(cluster.Status.BreakGlass == nil || !cluster.Status.BreakGlass.Active) &&
		(cluster.Status.OperationLock == nil || cluster.Status.OperationLock.Operation != api.ClusterOperationRestore) &&
		ServingPoolKnown(cluster)
}

// HandoffPending identifies a legacy voter pool whose completed strategy
// switch still needs verification against the live workload and routing.
func HandoffPending(c *api.OpenBaoCluster) bool {
	return c.Status.BlueGreen != nil && c.Status.ServingVoters() == nil
}

// ServingPoolKnown requires an unambiguous serving name before reading or
// repairing an established installation.
func ServingPoolKnown(cluster *api.OpenBaoCluster) bool {
	return RequireRollingUpdate(cluster) == nil && !HandoffPending(cluster)
}

// Use the cluster UID and the controller reference even when an object
// has the conventional name and labels.
func ownedPool(c *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.UID != "" && sts.DeletionTimestamp == nil && sts.Spec.Replicas != nil && *sts.Spec.Replicas >= 0 &&
		resourceownership.HasManagedControllerOwnerProof(sts, c, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// InstalledPool checks the identity of a running pool against the recorded
// topology. A missing network policy can prevent readiness, so the check
// uses the governing Service and ownership instead of Pod health.
func InstalledPool(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, pool string) bool {
	return poolIdentity(c, sts, pool) && *sts.Spec.Replicas > 0
}

// IsReaderSet identifies the read pool even when bootstrap or a drain
// deliberately holds the StatefulSet at zero replicas.
func IsReaderSet(c *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return poolIdentity(c, sts, constants.LabelValueOpenBaoWorkloadPoolReadReplica)
}

func poolIdentity(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, pool string) bool {
	if !ownedPool(c, sts) || sts.ResourceVersion == "" || sts.Spec.ServiceName != resourceidentity.HeadlessServiceName(c) {
		return false
	}
	labels := sts.Spec.Template.Labels
	role := labels[constants.LabelOpenBaoWorkloadPool]
	if pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return role == pool && sts.Name == resourceidentity.ReadReplicaStatefulSetName(c) && labels[constants.LabelOpenBaoRevision] == ""
	}
	revision := StableVoterRevision(c)
	return ServingPoolKnown(c) && pool == constants.LabelValueOpenBaoWorkloadPoolVoter && (role == "" || role == pool) &&
		sts.Name == resourceidentity.VoterStatefulSetName(c, revision) && sts.Name != resourceidentity.ReadReplicaStatefulSetName(c) &&
		labels[constants.LabelOpenBaoRevision] == revision
}
