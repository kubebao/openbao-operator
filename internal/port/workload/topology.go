package workload

import (
	"strings"

	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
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
	count := RollingInputsFor(cluster).ReadReplicas
	if readers := cluster.Status.ReadReplicas; readers != nil {
		return max(count, readers.DesiredReplicas, ptr.Deref(readers.ReadyReplicas, 0))
	}
	return count
}

// ServingVoterPool retains the recorded name across an operator upgrade.
// The previous controller can leave an idle record after switching to RollingUpdate.
func ServingVoterPool(status *openbaov1alpha1.OpenBaoClusterStatus) openbaov1alpha1.VoterPoolIdentity {
	if pool := status.ServingVoters(); pool != nil {
		return *pool
	}
	if bg := status.BlueGreen; bg != nil {
		return openbaov1alpha1.VoterPoolIdentity{Revision: strings.TrimSpace(bg.BlueRevision), ControllerRevision: strings.TrimSpace(bg.BlueControllerRevision)}
	}
	return openbaov1alpha1.VoterPoolIdentity{}
}

// SameOperation checks that a workload decision still belongs to the same
// operation. A renewal can change the expiry. A restore always holds voters.
func SameOperation(before, live *openbaov1alpha1.OperationLockStatus) bool {
	return (live == nil || live.Operation != openbaov1alpha1.ClusterOperationRestore) && before.SameReservation(live)
}
