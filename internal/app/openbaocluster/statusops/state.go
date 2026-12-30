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
	ReadReplicaReadinessKnown     bool
	ReadReplicaRegisteredReplicas int32
	ReadReplicaHealthyReplicas    int32
	ReadReplicaMembershipKnown    bool
	ReadReplicaAutopilotKnown     bool
	ReadServingAvailable          bool
	ReadServingKnown              bool

	voterClaims, readerClaims claimInventory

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
