package identity

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestPodResourceNamesFollowVoterOwnership(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao"}}
	cluster.Spec.Replicas = 1
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "promoted"})
	promoted := []string{"bao-promoted-0", "bao-promoted-1", "bao-promoted-2"}
	require.ElementsMatch(t, promoted, openBaoPodResourceNames(cluster, 1))

	cluster.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: "stale", GreenRevision: "other"}
	require.ElementsMatch(t, promoted, openBaoPodResourceNames(cluster, 1))

	require.ElementsMatch(t, slices.Concat(promoted, []string{"bao-promoted-3", "bao-promoted-4"}), openBaoPodResourceNames(cluster, 5))

	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseSyncing, BlueRevision: "promoted", GreenRevision: "candidate"}
	candidate := []string{"bao-candidate-0", "bao-candidate-1", "bao-candidate-2"}
	transition := slices.Concat(promoted, candidate, []string{"bao-0", "bao-1", "bao-2"})
	require.ElementsMatch(t, transition, openBaoPodResourceNames(cluster, 1))

	cluster.Status.BlueGreen.Phase = api.PhaseCleanup
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "candidate"})
	require.ElementsMatch(t, transition, openBaoPodResourceNames(cluster, 1))

	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	require.ElementsMatch(t, candidate, openBaoPodResourceNames(cluster, 1))
}

func TestPodResourceNamesBlueGreenBootstrap(t *testing.T) {
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao"}}
	cluster.Spec.Replicas, cluster.Spec.Version, cluster.Spec.Image = 3, "2.4.4", "openbao:2.4.4"
	cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	revision := portworkload.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, 3)
	original := []string{"bao-0", "bao-1", "bao-2"}
	bootstrap := slices.Concat(original, []string{"bao-" + revision + "-0", "bao-" + revision + "-1", "bao-" + revision + "-2"})
	require.ElementsMatch(t, bootstrap, openBaoPodResourceNames(cluster, 3))

	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{})
	require.ElementsMatch(t, original, openBaoPodResourceNames(cluster, 3))
}
