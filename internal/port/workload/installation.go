package workload

import (
	"strings"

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

// ServingPoolKnown requires an unambiguous serving name before reading or
// repairing an established installation.
func ServingPoolKnown(cluster *api.OpenBaoCluster) bool {
	topology := RecordedVoterTopology(cluster)
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return !topology.BlueGreen || cluster.Status.ServingVoters() != nil
	}
	green := strings.TrimSpace(bg.GreenRevision)
	if green == "" {
		return bg.Phase != api.PhaseCleanup
	}
	return green != topology.BlueRevision
}

// Use the cluster UID and the controller reference even when an object
// has the conventional name and labels.
func ownedPool(c *api.OpenBaoCluster, sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.UID != "" && sts.DeletionTimestamp == nil && sts.Spec.Replicas != nil && *sts.Spec.Replicas > 0 &&
		resourceownership.HasManagedControllerOwnerProof(sts, c, api.GroupVersion.WithKind("OpenBaoCluster"))
}

// InstalledPool checks the identity of a running pool against the recorded
// topology. A missing network policy can prevent readiness, so the check
// uses the governing Service and ownership instead of Pod health.
func InstalledPool(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, pool string) bool {
	if !ownedPool(c, sts) || sts.ResourceVersion == "" || sts.Spec.ServiceName != resourceidentity.HeadlessServiceName(c) {
		return false
	}
	labels := sts.Spec.Template.Labels
	role := labels[constants.LabelOpenBaoWorkloadPool]
	if pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return role == pool && sts.Name == resourceidentity.ReadReplicaStatefulSetName(c) && labels[constants.LabelOpenBaoRevision] == ""
	}
	revision := RecordedVoterTopology(c).ActiveRevision
	if bg := c.Status.BlueGreen; bg != nil && bg.Commitment != nil {
		expected := bg.Commitment.BlueUID
		if bg.Phase == api.PhaseRestoringReadReplicas || (revision != "" && revision == bg.GreenRevision) {
			expected = bg.Commitment.GreenUID
		}
		if expected == "" || sts.UID != expected {
			return false
		}
	}
	return pool == constants.LabelValueOpenBaoWorkloadPoolVoter && (role == "" || role == pool) &&
		sts.Name == resourceidentity.VoterStatefulSetName(c, revision) && sts.Name != resourceidentity.ReadReplicaStatefulSetName(c) &&
		labels[constants.LabelOpenBaoRevision] == revision
}
