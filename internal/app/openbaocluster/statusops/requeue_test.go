package statusops

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestDetermineStatusRequeue(t *testing.T) {
	t.Parallel()

	readReplicaCluster := func() *openbaov1alpha1.OpenBaoCluster {
		return &openbaov1alpha1.OpenBaoCluster{
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Replicas:     3,
				ReadReplicas: &openbaov1alpha1.ReadReplicaConfig{Replicas: 2},
			},
		}
	}
	convergedReadState := func() *StatusState {
		_, set := readerFixture()
		return &StatusState{
			ServingVoters:                 observedVoters(3, 3),
			ReadReplicaReadyReplicas:      2,
			ReadReplicaReadinessKnown:     true,
			ReadReplicaStatefulSet:        set,
			ReadReplicaRegisteredReplicas: 2,
			ReadReplicaHealthyReplicas:    2,
			ReadServingKnown:              true,
			ReadServingAvailable:          true,
			ReadReplicaMembershipKnown:    true,
			ReadReplicaAutopilotKnown:     true,
		}
	}
	changedReader := func(change func(*StatusState)) *StatusState {
		s := convergedReadState()
		change(s)
		return s
	}
	convergedOriginal := func() *openbaov1alpha1.OpenBaoCluster {
		return &openbaov1alpha1.OpenBaoCluster{
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				ReadyReplicas: 3,
				ReadReplicas: &openbaov1alpha1.ReadReplicaStatus{
					ReadyReplicas:      ptr.To(int32(2)),
					RegisteredReplicas: ptr.To(int32(2)),
					HealthyReplicas:    ptr.To(int32(2)),
				},
			},
		}
	}

	stale := observedVoters(3, 3)
	stale.ReadyReplicas = nil
	tests := []struct {
		name     string
		state    *StatusState
		original *openbaov1alpha1.OpenBaoCluster
		cluster  *openbaov1alpha1.OpenBaoCluster
		want     time.Duration
	}{
		{name: "nil guards return zero"},
		{
			name:     "stale status requeues",
			state:    &StatusState{ServingVoters: stale},
			original: &openbaov1alpha1.OpenBaoCluster{},
			cluster:  &openbaov1alpha1.OpenBaoCluster{},
			want:     constants.RequeueShort,
		},
		{
			name:     "partial voter readiness requeues",
			state:    &StatusState{ServingVoters: observedVoters(3, 1)},
			original: &openbaov1alpha1.OpenBaoCluster{},
			cluster:  &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3}},
			want:     constants.RequeueShort,
		},
		{
			name:     "voter readiness transition requeues",
			state:    &StatusState{ServingVoters: observedVoters(3, 3)},
			original: &openbaov1alpha1.OpenBaoCluster{Status: openbaov1alpha1.OpenBaoClusterStatus{ReadyReplicas: 2}},
			cluster:  &openbaov1alpha1.OpenBaoCluster{},
			want:     constants.RequeueShort,
		},
		{
			name:     "no published voter set does not requeue",
			state:    &StatusState{},
			original: &openbaov1alpha1.OpenBaoCluster{},
			cluster:  &openbaov1alpha1.OpenBaoCluster{},
		},
		{
			name:     "pending reduction with healthy publication uses normal cadence",
			state:    &StatusState{ServingVoters: observedVoters(5, 5)},
			original: &openbaov1alpha1.OpenBaoCluster{Status: openbaov1alpha1.OpenBaoClusterStatus{ReadyReplicas: 5}},
			cluster:  &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3}},
		},
		{
			name:     "pending expansion with healthy publication uses normal cadence",
			state:    &StatusState{ServingVoters: observedVoters(3, 3)},
			original: &openbaov1alpha1.OpenBaoCluster{Status: openbaov1alpha1.OpenBaoClusterStatus{ReadyReplicas: 3}},
			cluster:  &openbaov1alpha1.OpenBaoCluster{Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 5}},
		},
		{
			name:     "unobserved reader readiness requeues",
			state:    changedReader(func(s *StatusState) { s.ReadReplicaReadinessKnown = false }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:     "reader drain in progress requeues",
			state:    changedReader(func(s *StatusState) { *s.ReadReplicaStatefulSet.Spec.Replicas = 3 }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:     "partial read readiness requeues",
			state:    changedReader(func(s *StatusState) { s.ReadReplicaReadyReplicas = 1 }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:     "unknown read serving requeues",
			state:    changedReader(func(s *StatusState) { s.ReadServingKnown = false }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:     "unknown raft membership requeues",
			state:    changedReader(func(s *StatusState) { s.ReadReplicaMembershipKnown = false }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:     "unknown autopilot health requeues",
			state:    changedReader(func(s *StatusState) { s.ReadReplicaAutopilotKnown = false }),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
			want:     constants.RequeueShort,
		},
		{
			name:  "read replica status transition requeues",
			state: convergedReadState(),
			original: &openbaov1alpha1.OpenBaoCluster{
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					ReadyReplicas: 3,
					ReadReplicas: &openbaov1alpha1.ReadReplicaStatus{
						ReadyReplicas: ptr.To(int32(1)), RegisteredReplicas: ptr.To(int32(1)), HealthyReplicas: ptr.To(int32(1)),
					},
				},
			},
			cluster: readReplicaCluster(),
			want:    constants.RequeueShort,
		},
		{
			name:     "converged status does not requeue",
			state:    convergedReadState(),
			original: convergedOriginal(),
			cluster:  readReplicaCluster(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := determineStatusRequeue(logr.Discard(), PolicyInput{State: tt.state, Original: tt.original, Cluster: tt.cluster})
			if got.RequeueAfter != tt.want {
				t.Fatalf("RequeueAfter = %v, want %v", got.RequeueAfter, tt.want)
			}
		})
	}
}
