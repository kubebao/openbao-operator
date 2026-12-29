package statusops

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/kubebao/openbao-operator/internal/service/workload"
)

// StatusState holds observed cluster state used for status computation.
type StatusState struct {
	workload.ServingVoters

	// Read-replica StatefulSet observed state.
	ReadReplicaStatefulSet        *appsv1.StatefulSet
	ReadReplicaReadyReplicas      int32
	ReadReplicaRegisteredReplicas int32
	ReadReplicaHealthyReplicas    int32
	ReadReplicaMembershipKnown    bool
	ReadReplicaAutopilotKnown     bool
	ReadServingAvailable          bool
	ReadServingKnown              bool

	// Data PVC storage state.
	DataPVCCount             int
	DataPVCStorageClassNames []string
	DataPVCStorageClassUnset bool

	// Read-replica PVC storage state.
	ReadReplicaDataPVCCount             int
	ReadReplicaBoundPVCs                int32
	ReadReplicaDataPVCStorageClassNames []string
	ReadReplicaDataPVCStorageClassUnset bool

	// Pod state.
	Pod0             *corev1.Pod
	LeaderName       string
	LeaderCount      int
	Initialized      bool
	InitializedKnown bool
	Sealed           bool
	SealedKnown      bool

	// Backup state.
	BackupJobName    string
	BackupInProgress bool

	// Upgrade state (computed from cluster.Status).
	UpgradeFailed     bool
	UpgradeInProgress bool
}
