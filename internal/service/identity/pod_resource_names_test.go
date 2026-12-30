package identity

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestPodResourceNamesFollowVoterOwnership(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao"}}
	cluster.Spec.Replicas = 1
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "promoted"})
	promoted := []string{"bao-promoted-0", "bao-promoted-1", "bao-promoted-2"}
	require.ElementsMatch(t, promoted, openBaoPodResourceNames(cluster, 1, 0))

	cluster.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: "stale", GreenRevision: "other"}
	require.ElementsMatch(t, promoted, openBaoPodResourceNames(cluster, 1, 0))

	require.ElementsMatch(t, slices.Concat(promoted, []string{"bao-promoted-3", "bao-promoted-4"}), openBaoPodResourceNames(cluster, 5, 0))

	// A later edit cannot widen or shrink the names bound to this attempt.
	cluster.Status.BlueGreen = nil
	cluster.Status.Upgrade = &api.UpgradeProgress{
		ExecutionID: "accepted",
		Inputs:      &api.RollingUpgradeInputs{Replicas: 5, ReadReplicas: 1},
	}
	expected := slices.Concat(promoted, []string{"bao-promoted-3", "bao-promoted-4", "bao-read-0"})
	for _, requested := range []int32{1, 7} {
		cluster.Spec.Replicas = requested
		cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: requested - 1}
		require.ElementsMatch(t, expected, openBaoPodResourceNames(cluster, 3, 0))
	}
}

func TestPodResourceNamesKeepOriginalVoters(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao"}}
	cluster.Spec.Replicas, cluster.Spec.Version, cluster.Spec.Image = 3, "2.4.4", "openbao:2.4.4"
	original := []string{"bao-0", "bao-1", "bao-2"}
	require.ElementsMatch(t, original, openBaoPodResourceNames(cluster, 3, 0))

	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{ControllerRevision: "retained"})
	cluster.Spec.Version, cluster.Spec.Image = "2.5.5", "openbao:2.5.5"
	require.ElementsMatch(t, original, openBaoPodResourceNames(cluster, 3, 0))
}
