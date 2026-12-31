//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestWithdrawVersionBeforeAddingReaders(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	installStatefulSetMutationPolicy(t)
	t.Setenv("RELATED_IMAGE_OPENBAO", "openbao/openbao")
	f := newVoterScaleDownFixtureWithSetup(t, 1, func(cluster *api.OpenBaoCluster) {
		cluster.Spec.Image = ""
	})
	f.reportSettledPool(t, f.original)
	c := f.cluster
	c.Spec.Version = scaleDownTargetVersion
	require.NoError(t, k8sClient.Update(ctx, c))
	held := f.reconcile(t)
	held.Status.UpdateRevision = "pending"
	held.Status.UpdatedReplicas = 0
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, k8sClient.Status().Update(ctx, held))
	held = f.growUnderPartition(t, held)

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
