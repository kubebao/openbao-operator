//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestWithdrawSingleVoterPrefixBeforeAddingReaders(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, tt := range []struct {
		name, version string
		expand        bool
	}{
		{"single", "v" + scaleDownInitialVersion, false},
		{"expanded", "v" + scaleDownInitialVersion, true},
		{"new version", scaleDownTargetVersion, true},
	} {
		t.Run(tt.name, func(t *testing.T) { withdrawBeforeAddingReaders(t, tt.version, tt.expand) })
	}
}

func withdrawBeforeAddingReaders(t *testing.T, version string, expanded bool) {
	t.Helper()
	f := newVoterScaleDownFixtureWithSetup(t, 1, func(cluster *api.OpenBaoCluster) {
		cluster.Spec.Image = ""
	})
	f.reportSettledPool(t, f.original)
	c := f.cluster
	c.Spec.Version = version
	require.NoError(t, k8sClient.Update(ctx, c))
	held := f.reconcile(t)
	require.Equal(t, version != scaleDownTargetVersion, portworkload.HasVoterPrefixHold(held))
	held.Status.UpdateRevision = "pending"
	held.Status.UpdatedReplicas = 0
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	if expanded {
		held = f.growUnderPartition(t, held)
	}

	c.Spec.Version = scaleDownInitialVersion
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, k8sClient.Update(ctx, c))
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	reads := &appsv1.StatefulSet{}
	// A stale status and an absent StatefulSet can hide an earlier non-voter.
	f.raft.readers = 1
	require.Equal(t, held.Spec, f.reconcile(t).Spec)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, reads)))
	f.raft.readers = 0
	voters := f.reconcile(t)
	require.Equal(t, f.original.Annotations[constants.AnnotationResolvedMainImage], voters.Annotations[constants.AnnotationResolvedMainImage])
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, reads)))
	voters.Status.ObservedGeneration = voters.Generation
	voters.Status.UpdateRevision = voters.Status.CurrentRevision
	voters.Status.UpdatedReplicas = *voters.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, voters))
	f.reconcile(t)
	require.NoError(t, k8sClient.Get(ctx, key, reads))
	require.Equal(t, f.original.Annotations[constants.AnnotationResolvedMainImage], portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec))
	require.Empty(t, f.raft.steps)
}

func TestWithdrawSingleVoterPrefixBeforeReaderReduction(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, change := range []string{
		"remove pool", "request zero", "expand voters first",
		"different reader version", "restore v after bare registration",
	} {
		t.Run(change, func(t *testing.T) {
			originalVersion, targetVersion := scaleDownInitialVersion, "v"+scaleDownInitialVersion
			if change == "restore v after bare registration" {
				originalVersion, targetVersion = targetVersion, originalVersion
			}
			f := newVoterScaleDownFixtureWithSetup(t, 1, func(cluster *api.OpenBaoCluster) {
				cluster.Spec.Version = originalVersion
				cluster.Spec.Image = ""
				cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			})
			c := f.cluster
			f.raft.readers = 1
			f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
			key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
			createPoolClaimRange(t, c, key.Name, 0, 1)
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
				if change == "different reader version" {
					reportVoterRollout(t, s, s, 0, "2.7.99")
					return
				}
				f.reportSettledPool(t, s)
			}
			f.reportSettledPool(t, f.original)
			original := readPool()
			f.reportSettledPool(t, original)
			c.Spec.Version = targetVersion
			require.NoError(t, k8sClient.Update(ctx, c))
			held := f.reconcile(t)
			require.True(t, portworkload.HasVoterPrefixHold(held))
			require.Empty(t, held.Annotations[constants.AnnotationVoterRolloutTemplate])
			require.EqualValues(t, 1, *held.Spec.UpdateStrategy.RollingUpdate.Partition)
			held.Status.UpdateRevision = "pending"
			held.Status.UpdatedReplicas = 0
			held.Status.ObservedGeneration = held.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, held))

			target := readPool()
			require.Equal(t, "openbao/openbao:"+c.Spec.Version, target.Annotations[constants.AnnotationResolvedMainImage])
			replaceReader(target)
			if change == "expand voters first" {
				held = f.growUnderPartition(t, held)
			}
			markDepartingPodUnavailable(t, f.operator, target, false)
			target.Status.CurrentReplicas = 0
			target.Status.CurrentRevision = "previous"
			require.NoError(t, k8sClient.Status().Update(ctx, target))

			c.Spec.Version = originalVersion
			if change == "remove pool" {
				c.Spec.ReadReplicas = nil
			} else {
				c.Spec.ReadReplicas.Replicas = 0
			}
			require.NoError(t, k8sClient.Update(ctx, c))
			if change == "restore v after bare registration" {
				// A registration update can publish the bare version while
				// the held voter is still running the original prefixed tag.
				updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
					s.CurrentVersion = scaleDownInitialVersion
				})
			}
			if change == "different reader version" {
				require.Equal(t, held.Spec, f.reconcile(t).Spec)
				require.Empty(t, f.raft.steps)
				require.Equal(t, target.Spec, readPool().Spec, "a different reported version requires upgrade recovery")
				return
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
			voters := f.reconcile(t)
			require.Equal(t, original.Annotations[constants.AnnotationResolvedMainImage], voters.Annotations[constants.AnnotationResolvedMainImage])
			require.Empty(t, f.raft.steps)
			voters.Status.ObservedGeneration = voters.Generation
			voters.Status.UpdateRevision = voters.Status.CurrentRevision
			voters.Status.UpdatedReplicas = *voters.Spec.Replicas
			require.NoError(t, k8sClient.Status().Update(ctx, voters))
			f.reconcile(t)
			require.Equal(t, [][2]int32{{1, 0}}, f.raft.steps)
			require.Zero(t, *readPool().Spec.Replicas)
		})
	}
}
