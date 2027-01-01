package openbaocluster

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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

// A file system can need a Pod restart to finish an expansion. That restart
// waits while an upgrade holds the cluster, so the upgrade has to come second.
func TestUpgradeWaitsForStorageExpansion(t *testing.T) {
	const target = "2.6.6"
	for _, name := range []string{"data-example-1", "data-example-read-0"} {
		t.Run(name, func(t *testing.T) {
			f := newHeldFixture(t, func(o *heldObjects) {
				o.cluster.Spec.Version, o.cluster.Spec.Image = target, "openbao/openbao:"+target
			})
			setPending := func(status corev1.ConditionStatus) {
				claim := &corev1.PersistentVolumeClaim{}
				f.get(name, claim)
				claim.Status.Conditions = []corev1.PersistentVolumeClaimCondition{
					{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: status},
				}
				require.NoError(t, f.c.Status().Update(t.Context(), claim))
			}
			candidate := func() portworkload.UpgradeCandidate {
				var next portworkload.UpgradeCandidate
				_, err := f.r.WithCandidate(&next).Reconcile(t.Context(), logr.Discard(), f.cluster())
				require.NoError(t, err)
				return next
			}
			setPending(corev1.ConditionTrue)
			require.Nil(t, candidate().PublishVoters, "the upgrade must not start before the restart")
			setPending(corev1.ConditionFalse)
			accepted := candidate()
			require.NotNil(t, accepted.PublishVoters)

			// The expansion can also start after the upgrade has been accepted.
			setPending(corev1.ConditionTrue)
			before := f.set(heldVoters)
			result, err := accepted.PublishVoters(t.Context(), logr.Discard(), f.cluster(), nil)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, before.Spec, f.set(heldVoters).Spec)
		})
	}
}
