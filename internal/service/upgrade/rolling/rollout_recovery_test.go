package rolling

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestActivationRejectsRecreatedLeaderDuringProbe(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, _ := rollingRaftFixture(t, 1)
	cluster.Spec.Upgrade = &api.UpgradeConfig{Image: "openbao-upgrade:test", JWTAuthRole: "upgrade-role"}
	require.NoError(t, m.client.Update(ctx, cluster))
	labelRollingLeader(t, m, "bao-0")
	target := retryOrderPod(t, m, "bao-0")
	target.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	require.NoError(t, m.client.Update(ctx, target))
	m.clientFactory = func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{IsLeaderFunc: func(context.Context) (bool, error) {
			require.NoError(t, m.client.Delete(ctx, target))
			target.ResourceVersion, target.UID = "", "other-leader"
			require.NoError(t, m.client.Create(ctx, target))
			return true, nil
		}}, nil
	}
	done, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster, upgrade.NewMetrics(cluster.Namespace, cluster.Name))
	require.False(t, done)
	require.EqualValues(t, "other-leader", retryOrderPod(t, m, target.Name).UID)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.reader.List(ctx, jobs))
	require.Empty(t, jobs.Items, "the probe referred to the previous Pod")
	require.ErrorIs(t, err, errPartitionRetry)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
}

func TestActivationIgnoresReaderLeaderLabel(t *testing.T) {
	m, cluster, _, _ := rollingRaftFixture(t, 3)
	labelRollingLeader(t, m, "bao-1")
	reader := retryOrderPod(t, m, "bao-1")
	reader.Name, reader.ResourceVersion, reader.UID = resourceidentity.ReadReplicaStatefulSetName(cluster)+"-0", "", "reader"
	reader.Labels = resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	reader.Labels[portopenbao.LabelActive] = "true"
	require.NoError(t, m.client.Create(t.Context(), reader))
	name, err := m.currentLeaderPodByLabel(t.Context(), cluster)
	require.NoError(t, err)
	require.Equal(t, "bao-1", name)
}

// The partition write succeeded, but the controller still has its original
// checkpoint. Losing a second voter invalidates the first catch-up sample.
func TestActivationRecoversAfterVoterLossDuringCatchup(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := rollingRaftFixture(t, 3)
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 2
	require.NoError(t, m.client.Update(ctx, sts))
	labelRollingLeader(t, m, "bao-0")
	lower := retryOrderPod(t, m, "bao-1")
	lower.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	lower.Spec.Containers[0].Image = priorVoterImage
	require.NoError(t, m.client.Update(ctx, lower))
	metrics := upgrade.NewMetrics(cluster.Namespace, cluster.Name)
	reconcile := func(checkpoint, partition int32) {
		t.Helper()
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
		m.WithVoterRolloutGuard(workloadsvc.NewManager(m.client, m.scheme, "").WithRaftMembershipReader(observer))
		_, err := m.reconcileUpgradeExecution(ctx, logr.Discard(), cluster, metrics, "rolling")
		require.NoError(t, err)
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.Equal(t, partition, portworkload.VoterPartition(sts))
		require.Equal(t, checkpoint, cluster.Status.Upgrade.CurrentPartition)
		require.Nil(t, cluster.Status.Upgrade.Failure)
	}
	advanceIndex := func() {
		for name, peer := range observer.state.Servers {
			peer.LastIndex++
			observer.state.Servers[name] = peer
		}
	}
	reconcile(3, 2)
	require.NoError(t, m.client.Delete(ctx, lower))
	advanceIndex()
	reconcile(3, 2)
	lower.ResourceVersion, lower.UID = "", "recreated-under-partition"
	require.NoError(t, m.client.Create(ctx, lower))
	reconcile(3, 2)
	reconcile(3, 2) // The same Autopilot response cannot authorize progress.
	advanceIndex()
	reconcile(2, 2)
	require.Equal(t, []int32{2}, cluster.Status.Upgrade.CompletedPods)
	reconcile(2, 2) // Releasing voter 1 needs its own disruption check.
	advanceIndex()
	reconcile(2, 1)
	require.Equal(t, lower.UID, retryOrderPod(t, m, lower.Name).UID)
}

func TestRetryActivationWaitsForAcceptedPopulation(t *testing.T) {
	m, cluster, sts, _ := raftRetryFixture(t)
	inputs := portworkload.RollingInputsFor(cluster).RollingUpgradeInputs
	inputs.Replicas = 5
	cluster.Status.Upgrade.Inputs = &inputs
	require.ErrorIs(t, m.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster), errPartitionRetry)
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
}

func TestRetryActivationPreservesSingleVoterBoundary(t *testing.T) {
	for _, partition := range []int32{0, 1} {
		ctx := t.Context()
		m, cluster, sts, _ := raftRetryFixture(t)
		cluster.Spec.Replicas = 1
		require.NoError(t, m.client.Update(ctx, cluster))
		cluster.Status.Upgrade.CurrentPartition = partition
		cluster.Status.Upgrade.CompletedPods = nil
		seedUpgradeStatus(t, m.client, cluster)
		*sts.Spec.Replicas = 1
		*sts.Spec.UpdateStrategy.RollingUpdate.Partition = partition
		require.NoError(t, m.client.Update(ctx, sts))
		pod := retryOrderPod(t, m, "bao-0")
		pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
		require.NoError(t, m.client.Update(ctx, pod))
		require.NoError(t, m.resetRolloutPodsForRetry(ctx, logr.Discard(), cluster))
		require.Equal(t, pod.UID, retryOrderPod(t, m, pod.Name).UID)
	}
}

func TestRetryActivationDoesNotRecordForeignOriginal(t *testing.T) {
	m, cluster, sts, _ := raftRetryFixture(t)
	target := retryOrderPod(t, m, "bao-1")
	target.OwnerReferences[0].UID = "other-controller"
	require.NoError(t, m.client.Update(t.Context(), target))
	require.Error(t, m.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster))
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
	require.Equal(t, target.UID, retryOrderPod(t, m, target.Name).UID)
}

func TestRetryActivationRetainsHoldWhenRequestChangesDuringFinalCheck(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := raftRetryFixture(t)
	recovered := retryOrderPod(t, m, "bao-1")
	recovered.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	recovered.Spec.Containers[0].Image = cluster.Spec.Image
	require.NoError(t, m.client.Update(ctx, recovered))
	check := func() error { return m.resetRolloutPodsForRetry(ctx, logr.Discard(), cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	observer.refresh()
	observer.afterRead = func() {
		live := &api.OpenBaoCluster{}
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live))
		live.Spec.Upgrade.Requests.Retry = "superseding-retry"
		require.NoError(t, m.client.Update(ctx, live))
	}
	require.ErrorContains(t, check(), "rolling upgrade attempt changed")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, voterRetryHoldValue, sts.Annotations[constants.AnnotationVoterRetryHold])
	plan, found, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, plan.Complete)
}

// Old controllers could checkpoint a voter before it finished rolling.
// Neither a lower checkpoint nor a zero checkpoint proves that it returned.
func TestActivationObservesVotersBeyondCheckpoint(t *testing.T) {
	for _, checkpoint := range []int32{2, 0} {
		t.Run(fmt.Sprintf("checkpoint-%d", checkpoint), func(t *testing.T) {
			m, cluster, sts, observer := rollingRaftFixture(t, checkpoint)
			previous := retryOrderPod(t, m, "bao-2")
			previous.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
			require.NoError(t, m.client.Update(t.Context(), previous))
			before := cluster.Status.Upgrade.DeepCopy()

			done, err := m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster, upgrade.NewMetrics(cluster.Namespace, cluster.Name))
			require.NoError(t, err, "Kubernetes still owns the released voter")
			require.False(t, done, "checkpoint %d", checkpoint)
			require.Equal(t, before, cluster.Status.Upgrade)
			require.Zero(t, observer.observations)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, checkpoint, portworkload.VoterPartition(sts))
			require.Equal(t, previous.UID, retryOrderPod(t, m, previous.Name).UID)
		})
	}
}

func TestActivationWaitsForPreviousStepDown(t *testing.T) {
	for _, leader := range []string{"bao-0", "bao-1"} {
		t.Run(leader, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, observer := rollingRaftFixture(t, 2)
			labelRollingLeader(t, m, leader)
			observer.state.Leader = leader
			for i := range observer.configuration.Config.Servers {
				server := &observer.configuration.Config.Servers[i]
				server.Leader = server.NodeID == leader
			}
			job := runningStepDown(cluster, "bao-2")
			require.NoError(t, m.client.Create(ctx, job))
			metrics := upgrade.NewMetrics(cluster.Namespace, cluster.Name)
			done, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster, metrics)
			require.NoError(t, err)
			require.False(t, done)
			require.Zero(t, observer.observations, "do not start the next confirmation while an earlier executor can still act")
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, 2, portworkload.VoterPartition(sts))

			require.NoError(t, m.client.Delete(ctx, job))
			_, err = m.performPodByPodUpgrade(ctx, logr.Discard(), cluster, metrics)
			require.ErrorIs(t, err, errPartitionRetry)
			observer.refresh()
			_, err = m.performPodByPodUpgrade(ctx, logr.Discard(), cluster, metrics)
			require.NoError(t, err)
			require.Equal(t, []int32{2, 1}, cluster.Status.Upgrade.CompletedPods)
		})
	}
}

// The checkpoint binds repair authority to UIDs. It cannot change the
// descending order of eligible, healthy voters after a restart.
func TestRetryActivationUsesLiveOrder(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := retryOrderFixture(t)
	check := func() error { return m.resetRolloutPodsForRetry(ctx, logr.Discard(), cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	plan, found, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, plan.Pods, 2)
	plan.Pods[0], plan.Pods[1] = plan.Pods[1], plan.Pods[0]
	data, err := json.Marshal(plan)
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRetryReset] = string(data)
	require.NoError(t, m.client.Update(ctx, sts))

	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	observer.refresh()
	require.ErrorContains(t, check(), "waiting for the reset voter to rejoin")
	require.EqualValues(t, "bao-1", retryOrderPod(t, m, "bao-1").UID)
	err = m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, &corev1.Pod{})
	require.True(t, apierrors.IsNotFound(err))
}
