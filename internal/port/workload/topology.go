package workload

import (
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// InstallationStarted records whether cluster status rules out a new
// initialization. Missing status alone does not establish a fresh cluster.
// Callers also check the existing workloads, bootstrap marker and data.
func InstallationStarted(s *openbaov1alpha1.OpenBaoClusterStatus) bool {
	return s.Initialized || s.SelfInitialized || s.CurrentVersion != "" || s.Upgrade != nil
}

// DesiredReaders returns the requested steady reader count. A missing pool
// requests zero readers. The live pool can still need to drain.
func DesiredReaders(readers *openbaov1alpha1.ReadReplicaConfig) int32 {
	if readers == nil {
		return 0
	}
	return readers.Replicas
}

// ReaderPodCount includes readers that still need their names during scale-down.
func ReaderPodCount(cluster *openbaov1alpha1.OpenBaoCluster) int32 {
	count := DesiredReaders(cluster.Spec.ReadReplicas)
	if readers := cluster.Status.ReadReplicas; readers != nil {
		return max(count, readers.DesiredReplicas, readers.ReadyReplicas)
	}
	return count
}

// VoterTopology identifies the voter workloads for a single cluster observation.
type VoterTopology struct {
	// BlueGreen reports whether BlueGreen currently owns the workload.
	BlueGreen bool
	// BlueRevision identifies the source StatefulSet. An empty revision selects the original name.
	BlueRevision string
	// ActiveRevision identifies the serving voters, including after a strategy change.
	ActiveRevision string
	// ControllerRevision distinguishes unrevisioned Blue Pods from Green Pods during BlueGreen.
	ControllerRevision string
}

// ResolveVoterTopology derives an initial Blue revision only when BlueGreen
// owns the workload and has no status yet. A recorded empty revision preserves
// the original StatefulSet when switching from RollingUpdate.
func ResolveVoterTopology(cluster *openbaov1alpha1.OpenBaoCluster) VoterTopology {
	voters := RecordedVoterTopology(cluster)
	if voters.BlueGreen && cluster.Status.BlueGreen == nil && cluster.Status.ServingVoters() == nil {
		blue := OpenBaoClusterRevision(cluster.Spec.Version, resourceidentity.OpenBaoSpecImage(cluster), cluster.Spec.Replicas)
		voters.BlueRevision, voters.ActiveRevision = blue, blue
	}
	return voters
}

// RecordedVoterTopology identifies existing pools without deriving a bootstrap
// name from a request that may have changed since the first publication.
func RecordedVoterTopology(cluster *openbaov1alpha1.OpenBaoCluster) VoterTopology {
	if cluster == nil {
		return VoterTopology{}
	}

	pool := ServingVoterPool(&cluster.Status)
	voters := VoterTopology{
		BlueGreen:      EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen,
		ActiveRevision: pool.Revision,
		BlueRevision:   pool.Revision,
	}
	// The source can still exist after the routing decision. Keep its
	// name for cleanup until the operation retires the candidate record.
	if bg := cluster.Status.BlueGreen; bg != nil && pool.Revision != "" && pool.Revision == strings.TrimSpace(bg.GreenRevision) {
		voters.BlueRevision = strings.TrimSpace(bg.BlueRevision)
	}
	if voters.BlueGreen && pool.Revision == "" {
		voters.ControllerRevision = pool.ControllerRevision
	}
	return voters
}

// ServingVoterPool returns the committed routing decision. Older clusters
// retain their previous routing semantics until the operator adopts them.
func ServingVoterPool(status *openbaov1alpha1.OpenBaoClusterStatus) openbaov1alpha1.VoterPoolIdentity {
	if pool := status.ServingVoters(); pool != nil {
		return *pool
	}
	if bg := status.BlueGreen; bg != nil {
		if green := strings.TrimSpace(bg.GreenRevision); bg.Phase == openbaov1alpha1.PhaseCleanup && green != "" {
			return openbaov1alpha1.VoterPoolIdentity{Revision: green}
		}
		return openbaov1alpha1.VoterPoolIdentity{Revision: strings.TrimSpace(bg.BlueRevision), ControllerRevision: strings.TrimSpace(bg.BlueControllerRevision)}
	}
	return openbaov1alpha1.VoterPoolIdentity{}
}

// SurvivingPoolNames returns the StatefulSets that can outlive the active
// voters. The read pool has a fixed name and can remain after it is disabled in
// the spec. Blue and Green are known only while status records them.
func SurvivingPoolNames(cluster *openbaov1alpha1.OpenBaoCluster) []string {
	names := []string{resourceidentity.ReadReplicaStatefulSetName(cluster)}
	bg := cluster.Status.BlueGreen
	if bg == nil {
		return names
	}
	voters := ResolveVoterTopology(cluster)
	if voters.BlueRevision != voters.ActiveRevision {
		names = append(names, resourceidentity.VoterStatefulSetName(cluster, voters.BlueRevision))
	}
	if green := strings.TrimSpace(bg.GreenRevision); green != "" && green != voters.ActiveRevision {
		names = append(names, resourceidentity.VoterStatefulSetName(cluster, green))
	}
	return names
}

// SameOperation checks that a workload decision still belongs to the same
// operation. A renewal can change the expiry. A restore always holds voters.
func SameOperation(before, live *openbaov1alpha1.OperationLockStatus) bool {
	return (live == nil || live.Operation != openbaov1alpha1.ClusterOperationRestore) && before.SameReservation(live)
}
