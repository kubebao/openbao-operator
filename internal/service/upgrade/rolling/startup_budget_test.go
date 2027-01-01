package rolling

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestStartupBudgetExtendsRollingDeadline(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Spec.Replicas = 1
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	m := &Manager{candidate: publishedCandidate(t, servingSnapshotVoters(cluster))}
	inputs, err := m.transitionInputs(cluster)
	require.NoError(t, err)

	started := metav1.NewTime(time.Now().Add(-11 * time.Minute))
	cluster.Status.Upgrade = &api.UpgradeProgress{Inputs: inputs, StartedAt: &started}
	cluster.Spec.Probes = nil // A queued edit cannot shorten the accepted deadline.
	timeout := podReadyTimeout(cluster.Name, cluster)
	require.Equal(t, 20*time.Minute, timeout.Deadline)
	require.NoError(t, failUpgradeIfStartedTimeout(cluster, timeout))
	require.Nil(t, cluster.Status.Upgrade.Failure)

	cluster.Status.Upgrade.StartedAt = &metav1.Time{Time: time.Now().Add(-21 * time.Minute)}
	require.ErrorContains(t, failUpgradeIfStartedTimeout(cluster, timeout), "20m")
	require.NotNil(t, cluster.Status.Upgrade.Failure)
	require.Equal(t, upgrade.ReasonPodNotReady, cluster.Status.Upgrade.Failure.Reason)
	require.Contains(t, cluster.Status.Upgrade.Failure.Message, "20m")
}

func TestDefaultRollingDeadlineUnchanged(t *testing.T) {
	started := metav1.NewTime(time.Now().Add(-upgrade.DefaultPodReadyTimeout - time.Minute))
	cluster := &api.OpenBaoCluster{Status: api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{StartedAt: &started}}}
	require.Error(t, failUpgradeIfStartedTimeout(cluster, podReadyTimeout("bao-0", nil)))
}

func TestRollingStartupBudgetCoversSequentialVoters(t *testing.T) {
	for _, replicas := range []int32{1, 3, 5} {
		cluster := &api.OpenBaoCluster{Spec: api.OpenBaoClusterSpec{
			Replicas: replicas,
			Probes:   &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}},
		}}
		require.Equal(t, time.Duration(replicas)*20*time.Minute, rollingReadinessDeadline(cluster))
		cluster.Spec.Probes = nil
		require.Equal(t, upgrade.DefaultPodReadyTimeout, rollingReadinessDeadline(cluster))
	}
	cluster := &api.OpenBaoCluster{Spec: api.OpenBaoClusterSpec{
		Replicas: 3, ReadReplicas: &api.ReadReplicaConfig{Replicas: 2},
		Probes: &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}},
	}}
	require.Equal(t, 100*time.Minute, rollingReadinessDeadline(cluster), "read replicas also restart before voters")
	cluster = &api.OpenBaoCluster{Spec: api.OpenBaoClusterSpec{
		Replicas: math.MaxInt32,
		Probes:   &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 720}},
	}}
	require.Equal(t, time.Duration(upgrade.MaxRollingReadinessSeconds)*time.Second, rollingReadinessDeadline(cluster))
}
