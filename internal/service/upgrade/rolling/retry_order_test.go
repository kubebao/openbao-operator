package rolling

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

// A corrected template makes the last successful voter stale too. Either
// voter can become unavailable after the controller records the plan.
func retryOrderFixture(t *testing.T) (*Manager, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *rollingMembershipStub) {
	t.Helper()
	m, cluster, sts, observer := raftRetryFixture(t)
	higher := retryOrderPod(t, m, "bao-2")
	higher.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	require.NoError(t, m.client.Update(t.Context(), higher))
	return m, cluster, sts, observer
}

func TestRaftRetryRechecksReadinessAfterCheckpoint(t *testing.T) {
	m, cluster, sts, observer := retryOrderFixture(t)
	check := func() error { return m.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	key := client.ObjectKeyFromObject(sts)
	require.NoError(t, m.client.Get(t.Context(), key, sts))
	plan, found, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []retryResetPod{{Name: "bao-2", UID: "bao-2"}, {Name: "bao-1", UID: "bao-1"}}, plan.Pods)

	lower := retryOrderPod(t, m, "bao-1")
	lower.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Status().Update(t.Context(), lower))
	peer := observer.state.Servers[lower.Name]
	peer.Healthy = false
	observer.state.Servers[lower.Name] = peer
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.ErrorContains(t, check(), "has not refreshed")
	require.Equal(t, lower.UID, retryOrderPod(t, m, lower.Name).UID)
	peer = observer.state.Servers["bao-2"]
	peer.LastContact = refreshedRaftContact
	observer.state.Servers["bao-2"] = peer
	require.Error(t, check())
	require.True(t, apierrors.IsNotFound(m.client.Get(t.Context(), client.ObjectKeyFromObject(lower), &corev1.Pod{})))
	require.EqualValues(t, "bao-2", retryOrderPod(t, m, "bao-2").UID)

	// A controller restart must not replay the deletion or replace a healthy
	// voter before the replacement has caught up.
	replacement := lower.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "recovered-1", ""
	replacement.Labels[appsv1.StatefulSetRevisionLabel] = updatedRaftRevision
	replacement.Spec.Containers[0].Image = cluster.Spec.Image
	require.NoError(t, m.client.Create(t.Context(), replacement))
	m = &Manager{client: m.client, reader: m.client, scheme: m.scheme,
		voterRolloutGuard: workloadsvc.NewManager(m.client, m.scheme, "").WithRaftMembershipReader(observer)}
	require.ErrorContains(t, check(), "bao-1 readiness")
	require.Equal(t, replacement.UID, retryOrderPod(t, m, lower.Name).UID)
	replacement.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, m.client.Status().Update(t.Context(), replacement))
	require.ErrorContains(t, check(), "bao-1 to become healthy")
	require.EqualValues(t, "bao-2", retryOrderPod(t, m, "bao-2").UID)
	peer = observer.state.Servers["bao-1"]
	peer.Healthy = true
	observer.state.Servers["bao-1"] = peer
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	peer.LastContact = refreshedRaftContact
	observer.state.Servers["bao-1"] = peer
	require.Error(t, check())
	require.True(t, apierrors.IsNotFound(m.client.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: "bao-2"}, &corev1.Pod{})))
	require.NoError(t, m.client.Get(t.Context(), key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	current, _, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.Equal(t, plan, current)
}

func TestRaftRetryRechecksAuthorityDuringObservation(t *testing.T) {
	const (
		missingConfig = "missing config"
		changedConfig = "changed config"
	)
	for _, change := range []string{"checkpoint", "hold", "request", "attempt", "readiness", missingConfig, changedConfig} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, observer := retryOrderFixture(t)
			lower := retryOrderPod(t, m, "bao-1")
			lower.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, m.client.Status().Update(ctx, lower))
			check := func() error { return m.resetRolloutPodsForRetry(ctx, logr.Discard(), cluster) }
			require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
			peer := observer.state.Servers["bao-2"]
			peer.LastContact = refreshedRaftContact
			observer.state.Servers["bao-2"] = peer
			observer.afterRead = func() {
				switch change {
				case "checkpoint", "hold":
					require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
					if change == "hold" {
						sts = portworkload.WithPartition(sts, 0)
					} else {
						delete(sts.Annotations, constants.AnnotationVoterRetryReset)
					}
					require.NoError(t, m.client.Update(ctx, sts))
				case "request", "attempt":
					current := cluster.DeepCopy()
					require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), current))
					if change == "request" {
						current.Spec.Upgrade.Requests.Retry = "another-request"
						require.NoError(t, m.client.Update(ctx, current))
					} else {
						current.Status.Upgrade.ExecutionID = "another-attempt"
						require.NoError(t, m.client.Status().Update(ctx, current))
					}
				case "readiness":
					lower.Status.Conditions[0].Status = corev1.ConditionTrue
					require.NoError(t, m.client.Status().Update(ctx, lower))
				case missingConfig, changedConfig:
					config := &corev1.ConfigMap{}
					key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapName(cluster)}
					require.NoError(t, m.client.Get(ctx, key, config))
					if change == missingConfig {
						require.NoError(t, m.client.Delete(ctx, config))
					} else {
						config.Data["config.hcl"] += "\n# edited during retry"
						require.NoError(t, m.client.Update(ctx, config))
					}
				}
			}
			err := check()
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			require.Equal(t, 2, observer.observations)
			require.Equal(t, lower.UID, retryOrderPod(t, m, lower.Name).UID)
			require.EqualValues(t, "bao-2", retryOrderPod(t, m, "bao-2").UID)
			if change == missingConfig || change == changedConfig {
				require.ErrorContains(t, err, "waiting for ConfigMap")
			}
		})
	}
}

// Another correction can arrive while Kubernetes is recreating a voter from
// the previous one. The next plan must include that replacement.
func TestRetryWaitsForRecreationBeforeNextCorrection(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := retryOrderFixture(t)
	check := func() error { return m.resetRolloutPodsForRetry(ctx, logr.Discard(), cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	higher := retryOrderPod(t, m, "bao-2")
	observer.refresh()
	require.ErrorContains(t, check(), "waiting for the reset voter to rejoin")
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	higher.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	sts.Status.UpdateRevision = "second-correction"
	require.NoError(t, m.client.Status().Update(ctx, sts))
	require.ErrorContains(t, check(), "waiting for the recreation of voter bao-2")

	higher.UID, higher.ResourceVersion = "recreated", ""
	require.NoError(t, m.client.Create(ctx, higher))
	require.Error(t, check())
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	plan, _, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.Contains(t, plan.Pods, retryResetPod{Name: "bao-2", UID: "recreated"})
}

func TestRaftRetryLimitsTheOrderingException(t *testing.T) {
	ctx, logger := t.Context(), logr.Discard()
	m, cluster, sts, _ := retryOrderFixture(t)
	check := func() error { return m.resetRolloutPodsForRetry(ctx, logger, cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	lower := retryOrderPod(t, m, "bao-1")
	require.ErrorContains(t, m.voterRolloutGuard.CheckVoterRetry(ctx, logger, cluster, sts, lower), "updated revision on voter Pod bao-2")

	lower.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Status().Update(ctx, lower))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.ErrorContains(t, m.voterRolloutGuard.CheckVoterRollout(ctx, logger, cluster, sts, lower, true),
		"updated revision on voter Pod bao-2", "a normal rollout cannot use the retry exception")

	higher := retryOrderPod(t, m, "bao-2")
	higher.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Status().Update(ctx, higher))
	require.ErrorContains(t, check(), "bao-1 readiness", "a second unavailable voter must block the reset")
	higher.Finalizers = []string{"test.kubebao.org/hold"}
	require.NoError(t, m.client.Update(ctx, higher))
	require.NoError(t, m.client.Delete(ctx, higher))
	require.ErrorContains(t, check(), "previously requested Pod deletion")
	require.Equal(t, lower.UID, retryOrderPod(t, m, lower.Name).UID)
}
