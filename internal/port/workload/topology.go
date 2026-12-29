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
	if voters.BlueGreen && cluster.Status.BlueGreen == nil {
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

	bg := cluster.Status.BlueGreen
	blueGreen := EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen
	blue := StableVoterRevision(cluster)
	voters := VoterTopology{BlueGreen: blueGreen, BlueRevision: blue, ActiveRevision: blue}
	if bg == nil {
		return voters
	}
	if bg.Phase == openbaov1alpha1.PhaseCleanup {
		if green := strings.TrimSpace(bg.GreenRevision); green != "" {
			voters.ActiveRevision = green
		}
	}
	if blueGreen && voters.ActiveRevision == "" {
		voters.ControllerRevision = strings.TrimSpace(bg.BlueControllerRevision)
	}
	return voters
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
