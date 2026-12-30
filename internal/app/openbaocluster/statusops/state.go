package statusops

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubebao/openbao-operator/internal/service/workload"
)

type readerPresence uint8

const (
	readersAbsent readerPresence = iota
	readersPresent
	readersUnconfirmed
)

// StatusState holds observed cluster state used for status computation.
type StatusState struct {
	workload.ServingVoters

	// A pool can still serve traffic during a reduction even when the
	// requested ordinals have already disappeared from public status.
	readerPool                    readerPresence
	readerTemplate                metav1.ConditionStatus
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
}
