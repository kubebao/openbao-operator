//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestWithdrawPrefixBeforeReaderReduction(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, tt := range []struct {
		name       string
		voters     int32
		removePool bool
	}{
		{"single voter with a disabled pool", 1, false},
		{"three voters with a removed pool", 3, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixtureWithSetup(t, tt.voters, func(cluster *api.OpenBaoCluster) {
				cluster.Spec.Image = ""
				cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			})
			c := f.cluster
			f.raft.readers = 1
			f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
			key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
			readPool := func() *appsv1.StatefulSet {
				s := &appsv1.StatefulSet{}
				require.NoError(t, k8sClient.Get(ctx, key, s))
				require.Equal(t, portworkload.OpenBaoContainerImage(&s.Spec.Template.Spec), s.Annotations[constants.AnnotationResolvedMainImage])
				return s
			}
			controller := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
			replaceReader := func(s *appsv1.StatefulSet) {
				pod := &corev1.Pod{}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: key.Name + "-0"}, pod))
				require.NoError(t, controller.Delete(ctx, pod, client.GracePeriodSeconds(0)))
				f.reportSettledPool(t, s)
			}
			f.reportSettledPool(t, f.original)
			original := readPool()
			f.reportSettledPool(t, original)
			c.Spec.Version = "v" + scaleDownFixtureVersion
			require.NoError(t, k8sClient.Update(ctx, c))
			held := f.reconcile(t)
			require.True(t, portworkload.HasVoterPrefixHold(held))
			require.Equal(t, tt.voters > 1, held.Annotations[constants.AnnotationVoterRolloutTemplate] != "")
			require.Equal(t, tt.voters, *held.Spec.UpdateStrategy.RollingUpdate.Partition)
			held.Status.UpdateRevision = "pending"
			held.Status.UpdatedReplicas = 0
			held.Status.ObservedGeneration = held.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, held))

			target := readPool()
			require.Equal(t, "openbao/openbao:"+c.Spec.Version, target.Annotations[constants.AnnotationResolvedMainImage])
			replaceReader(target)
			markDepartingPodUnavailable(t, target)
			target.Status.CurrentReplicas = 0
			target.Status.CurrentRevision = "previous"
			require.NoError(t, k8sClient.Status().Update(ctx, target))

			c.Spec.Version = scaleDownFixtureVersion
			if tt.removePool {
				c.Spec.ReadReplicas = nil
			} else {
				c.Spec.ReadReplicas.Replicas = 0
			}
			require.NoError(t, k8sClient.Update(ctx, c))
			if tt.removePool {
				// Autopilot can remove a reader that cannot pull its image.
				// Absence alone must not release a count or block restoration.
				f.raft.readers = 0
			}
			// A fresh reconciler must keep both counts and the voter partition
			// until the reader Pod actually runs the restored image.
			for range 2 {
				require.Equal(t, held.Spec, f.reconcile(t).Spec)
				require.Nil(t, c.Status.Upgrade)
				require.Empty(t, f.raft.steps)
				restored := readPool()
				require.Equal(t, original.Annotations[constants.AnnotationResolvedMainImage], restored.Annotations[constants.AnnotationResolvedMainImage])
				require.EqualValues(t, 1, *restored.Spec.Replicas)
			}
			replaceReader(readPool())
			f.raft.readers = 1
			// A count-only reduction still passes through the ordinary Raft
			// guard. Voters remain held while the reader drains.
			require.Equal(t, held.Spec, f.reconcile(t).Spec)
			require.Equal(t, [][2]int32{{1, 0}}, f.raft.steps)
			require.Zero(t, *readPool().Spec.Replicas)
		})
	}
}
