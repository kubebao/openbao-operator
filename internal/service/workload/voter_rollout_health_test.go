package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type rolloutMembership struct {
	configuration *portopenbao.RaftConfigurationResponse
	state         *portopenbao.RaftAutopilotStateResponse
	err           error
	afterRead     func()
}

func (s *rolloutMembership) ReadRaftConfiguration(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error) {
	return s.configuration, s.err
}
func (s *rolloutMembership) ReadRaftAutopilotState(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error) {
	if s.afterRead != nil {
		s.afterRead()
	}
	return s.state, s.err
}

func (s *rolloutMembership) guard(c client.Client) *Manager {
	return NewManager(c, c.Scheme(), "").WithRaftMembershipReader(s)
}

func rolloutFollower() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-1", UID: "bao-1"}}
}

func rolloutGateFixture(t *testing.T) (client.Client, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *rolloutMembership) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "cluster"}, Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3}}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "set", Generation: 1,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))}, Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdateRevision: rolloutNewRevision}}
	objects := []client.Object{cluster, sts}
	observer := &rolloutMembership{configuration: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Index: 7}},
		state: &portopenbao.RaftAutopilotStateResponse{Leader: "bao-0", Servers: map[string]portopenbao.RaftAutopilotServerState{}}}
	for ordinal := 0; ordinal < 3; ordinal++ {
		name := fmt.Sprintf("bao-%d", ordinal)
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name),
			Labels: map[string]string{appsv1.StatefulSetRevisionLabel: rolloutNewRevision}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}})
		observer.configuration.Config.Servers = append(observer.configuration.Config.Servers, portopenbao.RaftServer{NodeID: name, Voter: true, Leader: ordinal == 0})
		observer.state.Voters = append(observer.state.Voters, name)
		observer.state.Servers[name] = portopenbao.RaftAutopilotServerState{ID: name, Healthy: true, NodeStatus: "alive", LastIndex: 2000, LastTerm: 3, LastContact: "1ms"}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	return c, cluster, sts, observer
}

func TestVoterRolloutRequiresFreshProgressAfterReady(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	check := func() error {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
	}
	peer := observer.state.Servers["bao-2"]
	peer.Healthy = false
	peer.LastIndex = 100
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(), "bao-2 to become healthy", "Kubernetes Ready must not release the next voter")
	peer.Healthy = true
	peer.LastIndex = 1990
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
	require.ErrorContains(t, check(), "has not refreshed", "a cached healthy response is insufficient")
	leader := observer.state.Servers["bao-0"]
	leader.LastIndex++
	observer.state.Servers["bao-0"] = leader
	require.ErrorContains(t, check(), "has not refreshed voter bao-2", "another peer's changed sample cannot establish fresh contact with the returning voter")
	peer.LastContact = freshVoterContact
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(), "has not reached observed leader index 2000")
	peer.LastIndex = 2000
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, check(), "the persisted observation remains usable after constructing another reconciler")
}

func TestVoterFreshnessAcceptsHeartbeatAfterContactAgeGrows(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	check := func() error {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
	}
	require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	var first voterRolloutObservation
	require.NoError(t, json.Unmarshal([]byte(sts.Annotations[constants.AnnotationVoterRolloutObservation]), &first))
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = "4ms"
	observer.state.Servers["bao-2"] = peer
	leader := observer.state.Servers["bao-0"]
	leader.LastIndex++
	observer.state.Servers["bao-0"] = leader
	require.ErrorContains(t, check(), "has not refreshed", "a growing age does not prove a heartbeat")
	require.ErrorContains(t, check(), "has not refreshed", "an unchanged cached sample remains insufficient")
	peer.LastContact = "2ms"
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, check(), "a reset from 4ms to 2ms proves a heartbeat even though the first sample was 1ms")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	var recorded voterRolloutObservation
	require.NoError(t, json.Unmarshal([]byte(sts.Annotations[constants.AnnotationVoterRolloutObservation]), &recorded))
	require.Equal(t, first.ObservedAt, recorded.ObservedAt, "contact observations cannot extend the receipt lifetime")
	require.Equal(t, first.LeaderIndex, recorded.LeaderIndex, "catch-up stays bound to the original leader index")
}

func TestVoterRolloutRejectsChangedPodIdentity(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	require.ErrorIs(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), portworkload.ErrVoterRolloutWaiting)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	observer.afterRead = func() {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: "ns", Name: "bao-2"}
		require.NoError(t, c.Get(t.Context(), key, pod))
		require.NoError(t, c.Delete(t.Context(), pod))
		pod.UID = "replacement"
		pod.ResourceVersion = ""
		require.NoError(t, c.Create(t.Context(), pod))
	}
	require.ErrorContains(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), "identities or readiness changed")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
}

func TestVoterRolloutClearsObservationOnLostRaftAccess(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	require.ErrorIs(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), portworkload.ErrVoterRolloutWaiting)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	observer.err = fmt.Errorf("permission denied")
	require.ErrorContains(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), "permission denied")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
}

func TestVoterRolloutRejectsAgingContactWithoutNewHeartbeat(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	check := func() error {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
	}
	require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting)
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = "2s"
	observer.state.Servers["bao-2"] = peer
	require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting, "an older retained heartbeat is not fresh contact")
	peer.LastContact = "500us"
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, check(), "a newer heartbeat permits an idle caught-up voter to proceed")
}

func TestVoterRolloutAcceptsAdvancedFollowerIndex(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	require.ErrorIs(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), portworkload.ErrVoterRolloutWaiting)
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex++
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true))
}

func TestBlueGreenResizeChecksHealthWithoutPartitionOrder(t *testing.T) {
	ctx := t.Context()
	c, cluster, sts, observer := rolloutGateFixture(t)
	sts.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
	require.NoError(t, c.Update(ctx, sts))
	sts.Status.CurrentRevision = "previous"
	require.NoError(t, c.Status().Update(ctx, sts))
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	require.NoError(t, c.Update(ctx, pod))

	check := func() error {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRestart(ctx, logr.Discard(), cluster, sts, "bao-1", false)
	}
	require.True(t, VoterRolloutOwnsReplacements(cluster, sts))
	require.ErrorContains(t, check(), "updated revision on voter Pod bao-2")
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	require.False(t, VoterRolloutOwnsReplacements(cluster, sts))
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.ErrorContains(t, check(), "has not refreshed")
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex++
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, check())
}

func TestVoterRestartUsesPublishedMembershipAndRequestedThresholds(t *testing.T) {
	t.Parallel()
	c, cluster, sts, observer := rolloutGateFixture(t)
	cluster.Spec.Replicas = 5
	cluster.Spec.Configuration = &openbaov1alpha1.OpenBaoConfiguration{
		Raft: &openbaov1alpha1.RaftConfig{Autopilot: &openbaov1alpha1.RaftAutopilotConfig{
			LastContactThreshold: "2s", MaxTrailingLogs: ptr.To(int32(1)),
		}},
	}
	request := cluster.DeepCopy()
	check := func(isLeader bool) error {
		t.Helper()
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRestart(t.Context(), logr.Discard(), cluster, sts, "bao-0", isLeader)
	}
	require.ErrorContains(t, check(false), "leadership of bao-0 differs")
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = "3s"
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(true), "current-term Raft contact from voter bao-2")
	peer.LastContact, peer.LastIndex = "1ms", 1998
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(true), "voter bao-2 to catch up")
	peer.LastIndex = 2000
	observer.state.Servers["bao-2"] = peer
	require.ErrorContains(t, check(true), "awaiting a fresh Autopilot observation")
	for _, name := range []string{"bao-1", "bao-2"} {
		sample := observer.state.Servers[name]
		sample.LastContact = freshVoterContact
		observer.state.Servers[name] = sample
	}
	require.NoError(t, check(true))
	require.Equal(t, request, cluster)
	require.EqualValues(t, 3, *sts.Spec.Replicas)
}

func TestResizeOnRetainedRevision(t *testing.T) {
	t.Run("promotion", func(t *testing.T) { testResizeOnRetainedRevision(t, false) })
	t.Run("upgrade before acceptance", func(t *testing.T) { testResizeOnRetainedRevision(t, true) })
}

func testResizeOnRetainedRevision(t *testing.T, upgrade bool) {
	t.Helper()
	ctx := t.Context()
	c, cluster, sts, observer := rolloutGateFixture(t)
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))},
	}
	sts.Annotations = map[string]string{constants.AnnotationVoterRolloutTemplate: deferredVoterTemplate + "template"}
	if upgrade {
		cluster.Status.Initialized = true
		cluster.Status.CurrentVersion = previousVoterVersion
		cluster.Spec.Version, cluster.Generation = requestedVoterVersion, 3
		// Generation 2 published the target. Generation 3 requested more disk.
		sts.Annotations = map[string]string{
			constants.AnnotationVoterRolloutTemplate: fmt.Sprintf("%064x", 1),
			constants.AnnotationVoterTemplateVersion: cluster.Spec.Version,
			constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
			constants.AnnotationResolvedMainImage:    "target",
			constants.AnnotationClusterGeneration:    "2",
		}
		sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "target"}}
	}
	require.NoError(t, c.Update(ctx, sts))
	sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = 3, 3, 3
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = rolloutNewRevision, "pending-after-handoff"
	require.NoError(t, c.Status().Update(ctx, sts))
	require.False(t, VoterRolloutOwnsReplacements(cluster, sts))
	for _, hold := range []string{constants.AnnotationVoterTemplateRepair, constants.AnnotationVoterRetryHold} {
		held := sts.DeepCopy()
		held.Annotations[hold] = voterRetryHoldValue
		require.True(t, VoterRolloutOwnsReplacements(cluster, held))
	}
	released := sts.DeepCopy()
	*released.Spec.UpdateStrategy.RollingUpdate.Partition = 2
	require.True(t, VoterRolloutOwnsReplacements(cluster, released))
	if upgrade {
		active := cluster.DeepCopy()
		active.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{}
		require.True(t, VoterRolloutOwnsReplacements(active, sts))
		for _, change := range []func(*appsv1.StatefulSet){
			func(s *appsv1.StatefulSet) { s.Status.UpdatedReplicas++ },
			func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas-- },
			func(s *appsv1.StatefulSet) { s.Generation++ },
			func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterRolloutTemplate] = "" },
		} {
			stale := sts.DeepCopy()
			change(stale)
			require.True(t, VoterRolloutOwnsReplacements(cluster, stale))
		}
	}

	check := func() error {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRestart(ctx, logr.Discard(), cluster, sts, "bao-1", false)
	}
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.ErrorContains(t, check(), "has not refreshed")
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex++
	observer.state.Servers["bao-2"] = peer
	require.NoError(t, check())
	// Even a lower ordinal must still run the retained revision.
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-0"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	require.NoError(t, c.Update(ctx, pod))
	require.ErrorContains(t, check(), "retained revision on voter Pod bao-0")
}
