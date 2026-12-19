//go:build integration

package integration

import (
	"strings"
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

const pendingVoterRevision = "pending-voter-revision"

func TestWithdrawPrefixBeforeReaderReduction(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, tt := range []struct {
		name       string
		voters     int32
		removePool bool
		reverse    bool
	}{
		{"single voter with a disabled pool", 1, false, false},
		{"three voters with a removed pool", 3, true, false},
		{"withdraw a leading v removal", 1, false, true},
		{"withdraw a leading v removal with three voters", 3, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			originalVersion, targetVersion := scaleDownFixtureVersion, "v"+scaleDownFixtureVersion
			if tt.reverse {
				originalVersion, targetVersion = targetVersion, originalVersion
			}
			f := newVoterScaleDownFixtureWithSetup(t, tt.voters, func(cluster *api.OpenBaoCluster) {
				cluster.Spec.Version = originalVersion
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
				require.Equal(t, portworkload.OpenBaoContainerImage(&s.Spec.Template.Spec),
					s.Annotations[constants.AnnotationResolvedMainImage])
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
			c.Spec.Version = targetVersion
			require.NoError(t, k8sClient.Update(ctx, c))
			held := f.reconcile(t)
			require.True(t, portworkload.HasVoterPrefixHold(held))
			require.Equal(t, tt.voters > 1, held.Annotations[constants.AnnotationVoterRolloutTemplate] != "")
			require.Equal(t, tt.voters, *held.Spec.UpdateStrategy.RollingUpdate.Partition)
			held.Status.UpdateRevision = pendingVoterRevision
			held.Status.UpdatedReplicas = 0
			held.Status.ObservedGeneration = held.Generation
			require.NoError(t, k8sClient.Status().Update(ctx, held))

			target := readPool()
			require.Equal(t, "openbao/openbao:"+c.Spec.Version, target.Annotations[constants.AnnotationResolvedMainImage])
			replaceReader(target)
			markDepartingPodUnavailable(t, target)
			target.Status.CurrentReplicas = 0
			target.Status.CurrentRevision = "prior-reader-revision"
			require.NoError(t, k8sClient.Status().Update(ctx, target))

			c.Spec.Version = originalVersion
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
			if tt.reverse {
				// A registration update can publish the bare version while
				// the held voter is still running the original prefixed tag.
				updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
					s.CurrentVersion = scaleDownFixtureVersion
				})
			}
			// A fresh reconciler must keep both counts and the voter partition
			// until the reader Pod actually runs the restored image.
			for range 2 {
				require.Equal(t, held.Spec, f.reconcile(t).Spec)
				require.Nil(t, c.Status.Upgrade)
				require.Empty(t, f.raft.steps)
				restored := readPool()
				require.Equal(t, original.Annotations[constants.AnnotationResolvedMainImage],
					restored.Annotations[constants.AnnotationResolvedMainImage])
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

func TestWithdrawPrefixBeforeFirstReadPool(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(cluster *api.OpenBaoCluster) { cluster.Spec.Image = "" })
	c := f.cluster
	f.reportSettledPool(t, f.original)
	c.Spec.Version = "v" + scaleDownFixtureVersion
	require.NoError(t, k8sClient.Update(ctx, c))
	held := f.reconcile(t)
	require.True(t, portworkload.HasVoterPrefixHold(held))
	held.Status.UpdateRevision = pendingVoterRevision
	held.Status.UpdatedReplicas = 0
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))

	c.Spec.Version = scaleDownFixtureVersion
	c.Spec.Replicas = 1
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, k8sClient.Update(ctx, c))
	// The voter decrement must finish before the new reader is published.
	reduced := f.reconcile(t)
	require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
	require.EqualValues(t, 2, *reduced.Spec.Replicas)
	require.Equal(t, held.Spec.Template, reduced.Spec.Template)
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.StatefulSet{})))
}

func TestWithdrawPrefixWithLegacyReader(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	f := newVoterScaleDownFixtureWithSetup(t, 1, func(c *api.OpenBaoCluster) {
		c.Spec.Image = ""
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	})
	c := f.cluster
	f.raft.readers = 1
	f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
	f.reportSettledPool(t, f.original)
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	reads := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, reads))
	f.reportSettledPool(t, reads)
	c.Spec.Version = "v" + scaleDownFixtureVersion
	require.NoError(t, k8sClient.Update(ctx, c))
	held := f.reconcile(t)
	require.True(t, portworkload.HasVoterPrefixHold(held))
	held.Status.UpdateRevision = pendingVoterRevision
	held.Status.UpdatedReplicas = 0
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	// Reproduce a pass interrupted after the voter publication. The
	// legacy reader still runs its original, fully settled template.
	live := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, live))
	before := live.DeepCopy()
	live.Spec = reads.Spec
	live.Annotations = reads.Annotations
	delete(live.Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.NoError(t, f.operator.Patch(ctx, live, client.MergeFrom(before)))
	live.Status = reads.Status
	live.Status.ObservedGeneration = live.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, live))
	c.Spec.Version = scaleDownFixtureVersion
	c.Spec.ReadReplicas = nil
	require.NoError(t, k8sClient.Update(ctx, c))
	require.Equal(t, held.Spec, f.reconcile(t).Spec)
	stamped := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, stamped))
	require.Equal(t, string(c.UID), stamped.Annotations[constants.AnnotationOpenBaoOwnerUID])
	require.Equal(t, reads.Spec, stamped.Spec)
	require.Empty(t, f.raft.steps)
	require.Equal(t, held.Spec, f.reconcile(t).Spec)
	require.Equal(t, [][2]int32{{1, 0}}, f.raft.steps)
}

func TestReductionWithInterruptedVoterPublication(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	for _, tt := range []struct {
		name    string
		cleanup bool
	}{
		{"partition locked before image change", false},
		{"original digest restored before cleanup", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixtureWithSetup(t, 3, func(cluster *api.OpenBaoCluster) {
				cluster.Spec.Image = ""
				if tt.cleanup {
					cluster.Spec.Image = "example.org/bao@sha256:" + strings.Repeat("a", 64)
				}
			})
			c, voters := f.cluster, f.original
			f.reportSettledPool(t, voters)
			before := voters.DeepCopy()
			*voters.Spec.UpdateStrategy.RollingUpdate.Partition = 3
			if tt.cleanup {
				// The requested image is back, with a pending configuration revision.
				voters.Annotations[constants.AnnotationVoterDigestSource] = c.Spec.Image
				voters.Spec.Template.Annotations["example.org/config"] = "updated-while-partitioned"
			} else {
				c.Spec.Version = "v" + scaleDownFixtureVersion
				require.NoError(t, k8sClient.Update(ctx, c))
				voters.Annotations[constants.AnnotationVoterPrefixHold] = string(voters.UID)
			}
			require.NoError(t, f.operator.Patch(ctx, voters, client.MergeFrom(before)))
			c.Spec.Replicas = 1
			require.NoError(t, k8sClient.Update(ctx, c))

			// A stale observation cannot prove that the partition still holds.
			frozen := f.reconcile(t)
			require.Empty(t, f.raft.steps)
			require.Equal(t, voters.Spec, frozen.Spec)
			frozen.Status.ObservedGeneration = frozen.Generation
			if tt.cleanup {
				frozen.Status.UpdateRevision = "new-config"
				frozen.Status.UpdatedReplicas = 0
			}
			require.NoError(t, k8sClient.Status().Update(ctx, frozen))
			reduced := f.reconcile(t)
			require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
			require.EqualValues(t, 2, *reduced.Spec.Replicas)
			require.Equal(t, voters.Spec.UpdateStrategy, reduced.Spec.UpdateStrategy)
			require.Equal(t, voters.Spec.Template, reduced.Spec.Template)
		})
	}
}

func TestWithdrawPrefixAfterVoterDigestRestoration(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) {
		c.Spec.Image = "example.org/bao@sha256:" + strings.Repeat("a", 64)
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	})
	c, voters := f.cluster, f.original
	f.raft.readers = 1
	f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
	f.reportSettledPool(t, voters)
	// Interrupt the pass after restoring the digest and before removing
	// the source annotation or updating the reader template.
	before := voters.DeepCopy()
	*voters.Spec.UpdateStrategy.RollingUpdate.Partition = 3
	voters.Annotations[constants.AnnotationVoterDigestSource] = c.Spec.Image
	voters.Spec.Template.Annotations["example.org/config"] = "held"
	require.NoError(t, f.operator.Patch(ctx, voters, client.MergeFrom(before)))
	voters.Status.ObservedGeneration = voters.Generation
	voters.Status.UpdateRevision = pendingVoterRevision
	voters.Status.UpdatedReplicas = 0
	require.NoError(t, k8sClient.Status().Update(ctx, voters))
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}
	reads := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, reads))
	before = reads.DeepCopy()
	target := "example.org/bao@sha256:" + strings.Repeat("b", 64)
	reads.Annotations[constants.AnnotationResolvedMainImage] = target
	for i := range reads.Spec.Template.Spec.Containers {
		if reads.Spec.Template.Spec.Containers[i].Name == constants.ContainerBao {
			reads.Spec.Template.Spec.Containers[i].Image = target
		}
	}
	require.NoError(t, f.operator.Patch(ctx, reads, client.MergeFrom(before)))
	f.reportSettledPool(t, reads)
	c.Spec.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, c))
	for range 2 {
		require.Equal(t, voters.Spec, f.reconcile(t).Spec)
		require.Empty(t, f.raft.steps)
		require.NoError(t, k8sClient.Get(ctx, key, reads))
		require.EqualValues(t, 1, *reads.Spec.Replicas)
		require.Equal(t, c.Spec.Image, reads.Annotations[constants.AnnotationResolvedMainImage])
		require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec))
	}
	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: key.Name + "-0"}, pod))
	controller := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	require.NoError(t, controller.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	f.reportSettledPool(t, reads)
	reduced := f.reconcile(t)
	require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
	require.EqualValues(t, 2, *reduced.Spec.Replicas)
	require.Equal(t, voters.Spec.UpdateStrategy, reduced.Spec.UpdateStrategy)
	require.Equal(t, voters.Spec.Template, reduced.Spec.Template)
}
