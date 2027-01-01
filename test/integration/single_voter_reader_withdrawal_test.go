//go:build integration

package integration

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestPublishedVersionDefersNewerVersionAndNewReaders(t *testing.T) {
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
	accepted := f.reconcile(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, accepted.Spec.UpdateStrategy.Type)
	c.Spec.Version = "2.7.4"
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}

	require.NoError(t, k8sClient.Update(ctx, c))
	require.Equal(t, accepted.Spec, f.reconcile(t).Spec)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c)}, &appsv1.StatefulSet{})))
	require.Empty(t, f.raft.steps)

}
