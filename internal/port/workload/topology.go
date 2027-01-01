package workload

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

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

// The CRD sets the same limits. The controller repeats them for clusters that an
// earlier CRD accepted, because it names every requested Pod in memory.
const (
	MaxVoters  = 15
	MaxReaders = 100
)

// CheckReplicaLimits rejects a request before its counts size anything.
func CheckReplicaLimits(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if n := cluster.Spec.Replicas; n > MaxVoters {
		return fmt.Errorf("spec.replicas is %d, but the maximum is %d", n, MaxVoters)
	}
	if n := DesiredReaders(cluster.Spec.ReadReplicas); n > MaxReaders {
		return fmt.Errorf("spec.readReplicas.replicas is %d, but the maximum is %d", n, MaxReaders)
	}
	return nil
}

// ObservedReaders includes both published and still-running readers. A
// reduction is incomplete until the StatefulSet controller observes it.
func ObservedReaders(cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet) int32 {
	if !IsReaderSet(cluster, set) {
		return 0
	}
	return max(*set.Spec.Replicas, set.Status.Replicas)
}

// ServingVoterPool retains the recorded name across an operator upgrade.
// The previous controller can leave an idle record after switching to RollingUpdate.
func ServingVoterPool(status *openbaov1alpha1.OpenBaoClusterStatus) openbaov1alpha1.VoterPoolIdentity {
	if pool := status.ServingVoters(); pool != nil {
		return *pool
	}
	if bg := status.BlueGreen; bg != nil {
		return openbaov1alpha1.VoterPoolIdentity{Revision: strings.TrimSpace(bg.BlueRevision)}
	}
	return openbaov1alpha1.VoterPoolIdentity{}
}

// SameOperation checks that a workload decision still belongs to the same
// operation. A renewal can change the expiry. A restore always holds voters.
func SameOperation(before, live *openbaov1alpha1.OperationLockStatus) bool {
	return (live == nil || live.Operation != openbaov1alpha1.ClusterOperationRestore) && before.SameReservation(live)
}
