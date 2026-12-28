package openbaocluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// A resource edit does not change Raft membership or rendered HCL. Even in
// this case the prepared removal must commit against the original revision.
func TestPoolReductionNeverPublishesPendingTemplate(t *testing.T) {
	for _, tt := range []struct {
		name            string
		voters, readers int32
	}{
		{"voters", 2, 2},
		{"readers", 3, 1},
		{"disable readers", 3, 0},
		{"both", 2, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newHeldFixture(t, func(o *heldObjects) {
				o.cluster.Spec.Replicas = tt.voters
				o.cluster.Spec.ReadReplicas.Replicas = tt.readers
				o.cluster.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("125m"),
				}}
			})
			beforeVoters, beforeReaders := f.set(heldVoters), f.set(heldReaders)
			require.NoError(t, f.reconcile())
			if tt.voters == 2 {
				*beforeVoters.Spec.Replicas = 2
				require.False(t, f.raft.peers[heldVoters+"-2"])
			} else {
				*beforeReaders.Spec.Replicas = 1
				require.False(t, f.raft.peers[heldReaders+"-1"])
			}
			require.Len(t, f.raft.peers, 4)
			require.Equal(t, beforeVoters.Spec, f.set(heldVoters).Spec)
			require.Equal(t, beforeReaders.Spec, f.set(heldReaders).Spec)
		})
	}
}
