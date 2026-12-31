package openbaocluster

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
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
			require.Nil(t, candidate().Publish, "the upgrade must not start before the restart")
			setPending(corev1.ConditionFalse)
			accepted := candidate()
			require.NotNil(t, accepted.Publish)

			// The expansion can also start after the upgrade has been accepted.
			setPending(corev1.ConditionTrue)
			before := f.set(heldVoters)
			result, err := accepted.Publish(t.Context(), logr.Discard(), f.cluster())
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, before.Spec, f.set(heldVoters).Spec)
		})
	}
}

func TestBoundUpgradeRecoversReaderPublication(t *testing.T) {
	for _, tc := range []struct {
		name                                                                    string
		removeReaders, retainData, replaceVoters, alreadyPublished, priorBudget bool
	}{
		{name: "prior image"},
		{name: "prior startup budget on the correct image", priorBudget: true},
		{name: "missing readers", removeReaders: true},
		{name: "missing readers with retained data", removeReaders: true, retainData: true},
		{name: "recreated voters", replaceVoters: true},
		{name: "readers on target", alreadyPublished: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t, func(o *heldObjects) {
				o.cluster.Spec.Maintenance = nil
				o.cluster.Spec.Version = "2.6.5"
				o.cluster.Spec.Image = "openbao/openbao:2.6.5"
			})
			ctx := t.Context()
			previous := f.set(heldReaders)
			require.NoError(t, f.reconcile())
			cluster, voters := f.cluster(), f.set(heldVoters)
			require.Equal(t, cluster.Spec.Image, portworkload.OpenBaoContainerImage(&voters.Spec.Template.Spec))
			// Interrupt between publishing voters and readers.
			readers := f.set(heldReaders)
			switch {
			case tc.priorBudget:
				bao := &readers.Spec.Template.Spec.Containers[0]
				require.Equal(t, constants.ContainerBao, bao.Name)
				bao.StartupProbe.FailureThreshold = 140
				require.NoError(t, f.c.Update(ctx, readers))
				require.NotEqual(t, portworkload.PublishedProbes(voters), portworkload.PublishedProbes(readers))
			case tc.removeReaders:
				require.NoError(t, f.c.Delete(ctx, readers))
				if !tc.retainData {
					for i := range *readers.Spec.Replicas {
						claim := &corev1.PersistentVolumeClaim{}
						f.get(fmt.Sprintf("data-%s-%d", readers.Name, i), claim)
						require.NoError(t, f.c.Delete(ctx, claim))
					}
				}
			case !tc.alreadyPublished:
				previous.ResourceVersion = readers.ResourceVersion
				require.NoError(t, f.c.Update(ctx, previous))
			}
			voters.Status.ObservedGeneration = voters.Generation
			voters.Status.UpdateRevision = "published"
			voters.Status.UpdatedReplicas = 0
			require.NoError(t, f.c.Status().Update(ctx, voters))
			voters = f.set(heldVoters)
			if tc.replaceVoters {
				voters.UID = "old-uid"
			}
			mgr := workloadsvc.NewManager(f.c, f.c.Scheme(), "")
			pub, ok := mgr.ObserveVoterUpgrade(cluster, voters)
			require.True(t, ok)
			id := upgrade.NewRollingPublicationID(cluster, voters, pub, "attempt", 10*time.Minute)
			require.NotEmpty(t, id)
			cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: id, CurrentPartition: 3, FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version}
			require.NoError(t, f.c.Status().Update(ctx, cluster))
			f.updateCluster(func(c *api.OpenBaoCluster) {
				c.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
			})
			before := f.set(heldVoters)
			if tc.retainData {
				require.ErrorContains(t, f.reconcile(), "over retained data")
				require.Equal(t, before.Spec, f.set(heldVoters).Spec)
				require.Equal(t, id, f.cluster().Status.Upgrade.ExecutionID)
				return
			}
			require.NoError(t, f.reconcile())
			require.Equal(t, before.Spec, f.set(heldVoters).Spec)
			require.Equal(t, id, f.cluster().Status.Upgrade.ExecutionID)
			after := f.set(heldReaders)
			if tc.replaceVoters {
				require.Equal(t, previous.Spec, after.Spec)
				return
			}
			if tc.alreadyPublished {
				require.Equal(t, readers.ResourceVersion, after.ResourceVersion)
			}
			require.Equal(t, cluster.Spec.Image, portworkload.OpenBaoContainerImage(&after.Spec.Template.Spec))
			require.Equal(t, portworkload.PublishedProbes(before), portworkload.PublishedProbes(after))
			require.Equal(t, voters.Annotations[constants.AnnotationVoterRolloutTemplate], f.set(heldVoters).Annotations[constants.AnnotationVoterRolloutTemplate])
		})
	}
}
