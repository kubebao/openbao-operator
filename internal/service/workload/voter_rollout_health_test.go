package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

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

type voterMembershipStub struct {
	configuration *portopenbao.RaftConfigurationResponse
	state         *portopenbao.RaftAutopilotStateResponse
	err           error
	onRead        func(string, *openbaov1alpha1.OpenBaoCluster)
}

func (s *voterMembershipStub) ReadRaftConfiguration(_ context.Context, _ logr.Logger, c *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error) {
	if s.onRead != nil {
		s.onRead("configuration", c)
	}
	return s.configuration, s.err
}

func (s *voterMembershipStub) ReadRaftAutopilotState(_ context.Context, _ logr.Logger, c *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error) {
	if s.onRead != nil {
		s.onRead(sampleAutopilot, c)
	}
	return s.state, s.err
}

func healthyVoterMembership(setName string) *voterMembershipStub {
	observer := &voterMembershipStub{
		configuration: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Index: 7}},
		state:         &portopenbao.RaftAutopilotStateResponse{Leader: setName + "-0", Servers: map[string]portopenbao.RaftAutopilotServerState{}},
	}
	for ordinal := range 3 {
		name := fmt.Sprintf("%s-%d", setName, ordinal)
		observer.configuration.Config.Servers = append(observer.configuration.Config.Servers, portopenbao.RaftServer{NodeID: name, Voter: true, Leader: ordinal == 0})
		observer.state.Voters = append(observer.state.Voters, name)
		observer.state.Servers[name] = portopenbao.RaftAutopilotServerState{ID: name, NodeStatus: "alive", Healthy: true, LastContact: "1ms", LastIndex: 2000, LastTerm: 3}
	}
	return observer
}

func (s *voterMembershipStub) guard(c client.Client) *Manager {
	return NewManager(c, c.Scheme(), "").WithRaftMembershipReader(s)
}

func rolloutFollower() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-1", UID: "bao-1"}}
}

func rolloutGateFixture(t *testing.T) (client.Client, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *voterMembershipStub) {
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
	observer := healthyVoterMembership(sts.Name)
	for ordinal := 0; ordinal < 3; ordinal++ {
		name := fmt.Sprintf("bao-%d", ordinal)
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name),
			Labels: map[string]string{appsv1.StatefulSetRevisionLabel: rolloutNewRevision}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}})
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

func TestVoterRolloutNeedsFreshContactFromEveryFollower(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	check := func(first, second string) error {
		t.Helper()
		for name, age := range map[string]string{"bao-1": first, "bao-2": second} {
			peer := observer.state.Servers[name]
			peer.LastContact = age
			observer.state.Servers[name] = peer
		}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		// No Pod is about to be replaced. Both followers must be current.
		return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, nil, false)
	}
	recorded := func() voterRolloutObservation {
		t.Helper()
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
		var got voterRolloutObservation
		require.NoError(t, json.Unmarshal([]byte(sts.Annotations["openbao.org/voter-rollout-observation"]), &got))
		return got
	}
	require.ErrorIs(t, check("1ms", "1ms"), portworkload.ErrVoterRolloutWaiting)
	want := recorded()
	require.NotEmpty(t, want.Context)
	require.False(t, want.ObservedAt.IsZero())
	require.EqualValues(t, 2000, want.LeaderIndex)
	require.Equal(t, map[string]voterFollowerObservation{
		"bao-1": {Index: 2000, LastContact: "1ms"},
		"bao-2": {Index: 2000, LastContact: "1ms"},
	}, want.Followers)
	leader := observer.state.Servers["bao-0"]
	leader.LastIndex++
	observer.state.Servers["bao-0"] = leader
	require.ErrorIs(t, check("4ms", "6ms"), portworkload.ErrVoterRolloutWaiting)
	want.Followers["bao-1"] = voterFollowerObservation{Index: 2000, LastContact: "4ms"}
	want.Followers["bao-2"] = voterFollowerObservation{Index: 2000, LastContact: "6ms"}
	require.Equal(t, want, recorded(), "update all bounds without renewing the receipt or moving its catch-up target")
	require.ErrorContains(t, check("2ms", "6000us"), "has not refreshed voter bao-2")
	require.Equal(t, want, recorded(), "equal durations and fresh contact cannot increase the bounds")
	require.NoError(t, check("2ms", "3ms"))
}

func TestVoterContactBoundsRejectUnusableAges(t *testing.T) {
	for _, tc := range []struct{ previous, current string }{
		{"", "1ms"}, {"bad", "1ms"}, {"-1ms", "1ms"}, {"1ms", "bad"}, {"1ms", "-1ms"},
	} {
		t.Run(tc.previous+"_to_"+tc.current, func(t *testing.T) {
			receipt := voterRolloutObservation{Followers: map[string]voterFollowerObservation{}}
			if tc.previous != "" {
				receipt.Followers["peer"] = voterFollowerObservation{LastContact: tc.previous}
			}
			changed, err := updateVoterContactBounds(&receipt, map[string]voterFollowerObservation{"peer": {LastContact: tc.current}})
			require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
			require.False(t, changed)
			require.Equal(t, tc.previous, receipt.Followers["peer"].LastContact)
		})
	}
}

func TestVoterRolloutRejectsChangedPodIdentity(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	require.ErrorIs(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), portworkload.ErrVoterRolloutWaiting)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	observer.onRead = func(operation string, _ *openbaov1alpha1.OpenBaoCluster) {
		if operation != sampleAutopilot {
			return
		}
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

func TestVoterRolloutRejectsChangedStatefulSet(t *testing.T) {
	c, cluster, sts, observer := rolloutGateFixture(t)
	key := client.ObjectKeyFromObject(sts)
	check := func() error {
		require.NoError(t, c.Get(t.Context(), key, sts))
		return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
	}
	require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting)
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex++
	observer.state.Servers["bao-2"] = peer
	observer.onRead = func(operation string, _ *openbaov1alpha1.OpenBaoCluster) {
		if operation == sampleAutopilot {
			live := &appsv1.StatefulSet{}
			require.NoError(t, c.Get(t.Context(), key, live))
			live.Generation++
			require.NoError(t, c.Update(t.Context(), live))
			live.Status.ObservedGeneration = live.Generation
			require.NoError(t, c.Status().Update(t.Context(), live))
		}
	}
	require.ErrorContains(t, check(), "StatefulSet changed during Raft observation")
	observer.onRead = nil
	require.NoError(t, check())
}

// An old observation says nothing about the current health of a follower.
func TestVoterRolloutRequiresRecentObservation(t *testing.T) {
	for name, age := range map[string]time.Duration{"expired": voterObservationLifetime + time.Second, "from the future": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			c, cluster, sts, observer := rolloutGateFixture(t)
			check := func() error {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
				return observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
			}
			advance := func() {
				peer := observer.state.Servers["bao-2"]
				peer.LastIndex++
				observer.state.Servers["bao-2"] = peer
			}
			require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			var saved voterRolloutObservation
			require.NoError(t, json.Unmarshal([]byte(sts.Annotations[constants.AnnotationVoterRolloutObservation]), &saved))
			saved.ObservedAt = saved.ObservedAt.Add(-age)
			data, err := json.Marshal(saved)
			require.NoError(t, err)
			sts.Annotations[constants.AnnotationVoterRolloutObservation] = string(data)
			require.NoError(t, c.Update(t.Context(), sts))

			advance()
			require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
			advance()
			require.NoError(t, check())
		})
	}
}

func TestVoterRolloutClearsObservationOnLostRaftAccess(t *testing.T) {
	for _, reads := range [][]string{{"configuration"}, {"configuration", sampleAutopilot}} {
		denied := reads[len(reads)-1]
		t.Run(denied, func(t *testing.T) {
			c, cluster, sts, observer := rolloutGateFixture(t)
			key := client.ObjectKeyFromObject(sts)
			require.ErrorIs(t, observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true), portworkload.ErrVoterRolloutWaiting)
			require.NoError(t, c.Get(t.Context(), key, sts))
			require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
			failure := fmt.Errorf("permission denied for %s", denied)
			var seen []string
			observer.onRead = func(operation string, _ *openbaov1alpha1.OpenBaoCluster) {
				seen = append(seen, operation)
				if operation == denied {
					observer.err = failure
				}
			}
			err := observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
			require.Equal(t, reads, seen)
			require.ErrorContains(t, err, "permission denied")
			require.ErrorIs(t, err, failure)
			require.NoError(t, c.Get(t.Context(), key, sts))
			require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
		})
	}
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

func TestResizeRequiresBothUpdatedVotersAndFreshHealth(t *testing.T) {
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
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	require.NoError(t, c.Update(ctx, pod))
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

func TestResizeBeforeUpgradeAcceptance(t *testing.T) {
	ctx := t.Context()
	c, cluster, sts, observer := rolloutGateFixture(t)
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))},
	}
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
	require.NoError(t, c.Update(ctx, sts))
	sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.CurrentReplicas = 3, 3, 3
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = rolloutNewRevision, "target"
	require.NoError(t, c.Status().Update(ctx, sts))
	require.False(t, VoterRolloutOwnsReplacements(cluster, sts))
	repair := sts.DeepCopy()
	repair.Annotations[constants.AnnotationVoterTemplateRepair] = repair.Annotations[constants.AnnotationVoterRolloutTemplate]
	require.True(t, VoterRolloutOwnsReplacements(cluster, repair))
	released := sts.DeepCopy()
	*released.Spec.UpdateStrategy.RollingUpdate.Partition = 2
	require.True(t, VoterRolloutOwnsReplacements(cluster, released))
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

func TestVoterRaftGuardUsesPublishedReplicaCount(t *testing.T) {
	for _, actual := range []*int32{nil, ptr.To(int32(0)), ptr.To(int32(1)), ptr.To(int32(3))} {
		name := "unset"
		if actual != nil {
			name = fmt.Sprint(*actual)
		}
		t.Run(name, func(t *testing.T) {
			c, cluster, sts, observer := rolloutGateFixture(t)
			cluster.Spec.Replicas = 1
			sts.Spec.Replicas = actual
			peer := observer.state.Servers["bao-2"]
			peer.Healthy = false
			observer.state.Servers["bao-2"] = peer
			err := observer.guard(c).CheckVoterRollout(t.Context(), logr.Discard(), cluster, sts, rolloutFollower(), true)
			if actual != nil && *actual == 1 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
			}
		})
	}
}

func TestVoterRevisionRule(t *testing.T) {
	_, cluster, rolling, _ := voterTemplateFixture(t)
	rolling.Name = "bao-17"
	marker := rolling.Annotations[constants.AnnotationVoterRolloutTemplate]
	upgrading := cluster.DeepCopy()
	upgrading.Name, upgrading.Status.CurrentVersion = "bao-17", previousVoterVersion
	frozen := rolling.DeepCopy()
	*frozen.Spec.UpdateStrategy.RollingUpdate.Partition = 3
	frozen.Status.Replicas, frozen.Status.CurrentReplicas, frozen.Status.ReadyReplicas = 3, 3, 3
	frozen.OwnerReferences[0].Name = upgrading.Name
	frozen.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
	frozen.Annotations[constants.AnnotationVoterRolloutTemplate] = fmt.Sprintf("%064x", 1)
	frozen.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	frozen.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	frozen.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	frozen.Annotations[constants.AnnotationClusterGeneration] = "1"
	onDelete := rolling.DeepCopy()
	onDelete.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}

	repair := onDelete.DeepCopy()
	repair.Annotations[constants.AnnotationVoterTemplateRepair] = marker
	retry := onDelete.DeepCopy()
	retry.Annotations[constants.AnnotationVoterRetryReset] = "checkpoint"
	failed := cluster.DeepCopy()
	failed.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: "PodNotReady"}}

	replace := voterDisruption{target: "bao-17-1", replacing: true}
	unavailable := replace
	unavailable.retryPod = &corev1.Pod{}
	ready := replace
	ready.retryPod = &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}

	// Each entry gives the required revision for ordinals 0, 1 and 2.
	// An empty entry leaves the revision unrestricted.
	allUpdated := [3]string{"new", "new", "new"}
	higherUpdated := [3]string{"", "", "new"}
	for _, tt := range []struct {
		name    string
		cluster *openbaov1alpha1.OpenBaoCluster
		set     *appsv1.StatefulSet
		action  voterDisruption
		want    [3]string
	}{
		{"normal replacement", cluster, rolling, replace, higherUpdated},
		{"first ordinal", cluster, rolling, voterDisruption{target: "bao-17-0"}, [3]string{"", "new", "new"}},
		{"last ordinal", cluster, rolling, voterDisruption{target: "bao-17-2"}, [3]string{}},
		{"completion", cluster, rolling, voterDisruption{}, allUpdated},
		{"repair", cluster, repair, replace, [3]string{}},
		{"repair completion", cluster, repair, voterDisruption{}, allUpdated},
		{"unmarked OnDelete", cluster, onDelete, replace, higherUpdated},
		{"frozen upgrade", upgrading, frozen, replace, [3]string{"old", "old", "old"}},
		{"frozen upgrade without replacement", upgrading, frozen, voterDisruption{target: replace.target}, higherUpdated},
		{"frozen upgrade completion", upgrading, frozen, voterDisruption{}, allUpdated},
		{"unavailable retry", failed, retry, unavailable, [3]string{}},
		{"ready retry", failed, retry, ready, higherUpdated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := tt.action.revisionRule(tt.cluster, tt.set)
			require.NoError(t, err)
			for ordinal, want := range tt.want {
				name := fmt.Sprintf("%s-%d", tt.set.Name, ordinal)
				for _, revision := range []string{"old", "new", ""} {
					live := &corev1.Pod{Spec: *tt.set.Spec.Template.Spec.DeepCopy()}
					live.Name = name
					live.Labels = map[string]string{appsv1.StatefulSetRevisionLabel: revision}
					err := rule.check(tt.set, int32(ordinal), live)
					require.Equal(t, want == "" || want == revision, err == nil, "%s revision %q: %v", name, revision, err)
					if want == "new" && revision == want {
						live.Spec.Containers[0].Image += "-different"
						require.ErrorContains(t, rule.check(tt.set, int32(ordinal), live), "published image")
					}
				}
			}
		})
	}
}

func TestVoterRevisionRuleRejectsInvalidTargetBeforePodReads(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	// A premature Pod read returns NotFound instead of the validation error.
	reader := fake.NewClientBuilder().Build()
	for _, target := range []string{"bao", "other-1", "bao--1", "bao-+1", "bao-01", "bao-3", "bao-4294967297"} {
		_, err := observeVoterPods(t.Context(), reader, cluster, sts, voterDisruption{target: target})
		require.ErrorContains(t, err, "outside the voter StatefulSet", target)
	}

	action := voterDisruption{target: "other-1", retryPod: &corev1.Pod{}}
	_, err := observeVoterPods(t.Context(), reader, cluster, sts, action)
	require.ErrorContains(t, err, "retry hold and checkpoint")
	sts.Generation++
	_, err = observeVoterPods(t.Context(), reader, cluster, sts, action)
	require.ErrorContains(t, err, "has not observed")
}

const sampleAutopilot = "autopilot"

func TestVoterCorrectionVerifiesRemainingVoters(t *testing.T) {
	ctx := t.Context()
	c, cluster, sts, observer := rolloutGateFixture(t)
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{Inputs: &openbaov1alpha1.RollingUpgradeInputs{TransitionHash: "attempt", VoterCorrection: true}}
	change := func(name string, ready bool) {
		t.Helper()
		pod := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod))
		if ready {
			pod.Labels[appsv1.StatefulSetRevisionLabel] = "before-correction"
			require.NoError(t, c.Update(ctx, pod))
		} else {
			pod.Status.Conditions = nil
			require.NoError(t, c.Status().Update(ctx, pod))
		}
	}
	change("bao-2", false)
	change("bao-1", true)
	check := func() error {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		return observer.guard(c).CheckVoterRollout(ctx, logr.Discard(), cluster, sts, nil, false)
	}
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.ErrorContains(t, check(), "has not refreshed")
	peer := observer.state.Servers["bao-1"]
	peer.LastIndex++
	observer.state.Servers["bao-1"] = peer
	require.NoError(t, check())
	change("bao-1", false)
	require.ErrorIs(t, check(), portworkload.ErrVoterRolloutWaiting)
}
