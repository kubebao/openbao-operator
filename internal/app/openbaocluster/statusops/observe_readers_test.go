package statusops

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func readerFixture() (*api.OpenBaoCluster, *appsv1.StatefulSet) {
	c := &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", UID: "cluster"},
		Spec:       api.OpenBaoClusterSpec{Replicas: 3, ReadReplicas: &api.ReadReplicaConfig{Replicas: 2}},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ReadReplicaStatefulSetName(c), Namespace: c.Namespace, UID: "readers", Generation: 3,
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Spec:   appsv1.StatefulSetSpec{ServiceName: resourceidentity.HeadlessServiceName(c), Replicas: ptr.To(int32(2))},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 3, Replicas: 2, ReadyReplicas: 2},
	}
	sts.Spec.Template.Labels = resourceidentity.ReadReplicaPodSelectorLabels(c)
	return c, sts
}

func readerPod(c *api.OpenBaoCluster, sts *appsv1.StatefulSet, ordinal int) *corev1.Pod {
	name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: c.Namespace, UID: types.UID(name), Labels: resourceidentity.ReadReplicaPodSelectorLabels(c),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func TestReaderStatefulSetEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet)
		ready  *int32
	}{
		{"missing", nil, ptr.To(int32(0))},
		{"current", func(*appsv1.StatefulSet) {}, ptr.To(int32(2))},
		{"one ready", func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas = 1 }, ptr.To(int32(1))},
		{"held at zero", func(s *appsv1.StatefulSet) {
			*s.Spec.Replicas, s.Status.Replicas, s.Status.ReadyReplicas = 0, 0, 0
		}, ptr.To(int32(0))},
		{"old owner", func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "older" }, nil},
		{"missing annotation", func(s *appsv1.StatefulSet) { s.Annotations = nil }, nil},
		{"different service", func(s *appsv1.StatefulSet) { s.Spec.ServiceName = "unrelated" }, nil},
		{"wrong role", func(s *appsv1.StatefulSet) { s.Spec.Template.Labels = nil }, nil},
		{"revision", func(s *appsv1.StatefulSet) { s.Spec.Template.Labels[constants.LabelOpenBaoRevision] = "voter-revision" }, nil},
		{"terminating", func(s *appsv1.StatefulSet) {
			s.DeletionTimestamp = ptr.To(metav1.Now())
			s.Finalizers = []string{"hold"}
		}, nil},
		{"stale", func(s *appsv1.StatefulSet) { s.Status.ObservedGeneration-- }, nil},
		{"not observed", func(s *appsv1.StatefulSet) { s.Generation, s.Status.ObservedGeneration = 0, 0 }, nil},
		{"missing size", func(s *appsv1.StatefulSet) { s.Spec.Replicas = nil }, nil},
		{"impossible count", func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas = 3 }, nil},
		{"inconsistent total", func(s *appsv1.StatefulSet) { s.Status.Replicas = 1 }, nil},
		{"shifted ordinals", func(s *appsv1.StatefulSet) { s.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 1} }, nil},
		{"extra readers, all ready", func(s *appsv1.StatefulSet) {
			*s.Spec.Replicas, s.Status.Replicas, s.Status.ReadyReplicas = 3, 3, 3
		}, ptr.To(int32(2))},
		{"extra readers, none ready", func(s *appsv1.StatefulSet) {
			*s.Spec.Replicas, s.Status.Replicas, s.Status.ReadyReplicas = 3, 3, 0
		}, ptr.To(int32(0))},
		{"extra readers, partial count", func(s *appsv1.StatefulSet) { *s.Spec.Replicas, s.Status.Replicas = 3, 3 }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sts := readerFixture()
			builder := fake.NewClientBuilder()
			if tc.change != nil {
				tc.change(sts)
				builder.WithObjects(sts)
			}
			state := &StatusState{}
			require.NoError(t, gatherReadReplicaSet(t.Context(), builder.Build(), c, state))
			require.Equal(t, tc.ready != nil, state.ReadReplicaReadinessKnown)
			require.Equal(t, ptr.Deref(tc.ready, 0), state.ReadReplicaReadyReplicas)
		})
	}
}

func TestReaderObservationDependencies(t *testing.T) {
	t.Parallel()
	c, sts := readerFixture()
	down := errors.New("unavailable")
	reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, k client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == sts.Name {
				return down
			}
			return k.Get(ctx, key, obj, opts...)
		},
	}).Build()
	membership := fakeMembershipRuntime{
		config: &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: []bao.RaftServer{{NodeID: "example-read-0"}}}},
		autopilot: &bao.RaftAutopilotStateResponse{Servers: map[string]bao.RaftAutopilotServerState{
			"example-read-1": {Status: "non-voter", Healthy: true},
		}},
	}
	state, err := (Dependencies{Reader: reader, MembershipRuntime: membership}).GatherState(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.False(t, state.ReadReplicaReadinessKnown)
	require.True(t, state.ReadReplicaMembershipKnown)
	require.EqualValues(t, 1, state.ReadReplicaRegisteredReplicas)
	require.True(t, state.ReadReplicaAutopilotKnown)
	require.EqualValues(t, 1, state.ReadReplicaHealthyReplicas)

	ready := fake.NewClientBuilder().WithObjects(sts).Build()
	state, err = (Dependencies{Reader: ready, MembershipRuntime: fakeMembershipRuntime{err: down}}).GatherState(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.True(t, state.ReadReplicaReadinessKnown)
	require.False(t, state.ReadReplicaMembershipKnown)
	require.False(t, state.ReadReplicaAutopilotKnown)
	require.False(t, state.ReadServingKnown)
}

func TestReaderMembershipMatchesExactDistinctNonVoters(t *testing.T) {
	t.Parallel()
	c, _ := readerFixture()
	const first = "example-read-0"
	const host = "example-read-0.example.default.svc:8201"
	for _, tc := range []struct {
		name    string
		servers []bao.RaftServer
		want    *int32
	}{
		{"missing inventory", nil, nil},
		{"observed empty", []bao.RaftServer{}, ptr.To(int32(0))},
		{"distinct ID and DNS", []bao.RaftServer{
			{NodeID: first},
			{NodeID: "opaque", Address: "https://example-read-1.example.default.svc.cluster.local:8201"},
		}, ptr.To(int32(2))},
		{"unrelated", []bao.RaftServer{
			{NodeID: "example-read-0-copy"}, {NodeID: "example-read-01"}, {NodeID: "example-read-2"},
			{NodeID: first, Voter: true}, {NodeID: "other", Address: "not-" + host},
			{Address: "example-read-1.example.other.svc:8201"}, {Address: "example-read-1.example.default.svc:8200"},
		}, ptr.To(int32(0))},
		{"ID with IP address", []bao.RaftServer{{NodeID: first, Address: "10.0.0.1:8201"}}, ptr.To(int32(1))},
		{"address only", []bao.RaftServer{{Address: host}}, ptr.To(int32(1))},
		{"ID in another pool", []bao.RaftServer{
			{NodeID: "shared", Address: host}, {NodeID: "shared", Voter: true, Address: "example-0.example.default.svc:8201"},
		}, nil},
		{"same peer twice", []bao.RaftServer{{NodeID: first, Address: host}, {NodeID: first, Address: host}}, ptr.To(int32(1))},
		{"two IDs claim one reader", []bao.RaftServer{{NodeID: "a", Address: host}, {NodeID: "b", Address: host}}, nil},
		{"ID and address disagree", []bao.RaftServer{{NodeID: "example-read-1", Address: host}}, nil},
		{"reused ID", []bao.RaftServer{{NodeID: "a", Address: host}, {NodeID: "a", Address: "example-read-1.example.default.svc:8201"}}, nil},
		{"conflicting roles", []bao.RaftServer{{NodeID: first, Voter: true}, {NodeID: first}}, nil},
		{"nonvoter leader", []bao.RaftServer{{NodeID: first, Leader: true}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := fakeMembershipRuntime{config: &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: tc.servers}}}
			state := &StatusState{}
			gatherRaftMembershipState(t.Context(), logr.Discard(), runtime, c, state)
			require.Equal(t, tc.want != nil, state.ReadReplicaMembershipKnown)
			require.Equal(t, ptr.Deref(tc.want, 0), state.ReadReplicaRegisteredReplicas)
		})
	}
}

func TestReaderAutopilotIdentifiesNonVotersIndependently(t *testing.T) {
	t.Parallel()
	c, _ := readerFixture()
	const first = "example-read-0"
	const second = "example-read-1"
	type servers = map[string]bao.RaftAutopilotServerState
	for _, tc := range []struct {
		name              string
		inventory         servers
		voters, nonVoters []string
		want              *int32
	}{
		{"missing inventory", nil, nil, nil, nil},
		{"empty", servers{}, nil, nil, ptr.To(int32(0))},
		{"by ID and name", servers{
			first:    {ID: first, Healthy: true},
			"opaque": {ID: "opaque", Name: second, Healthy: true},
		}, nil, []string{first, "opaque"}, ptr.To(int32(2))},
		{"by address and role", servers{
			"uuid": {Address: "example-read-1.example.default.svc:8201", Status: "non-voter", Healthy: true},
			first:  {Name: first, Status: "non-voter", Healthy: false},
		}, nil, nil, ptr.To(int32(1))},
		{"voters and unrelated", servers{
			first:  {ID: first, Healthy: true},
			second: {ID: second, Status: "leader", Healthy: true},
			"x":    {Name: "example-read-2", Status: "non-voter", Healthy: true},
			"y":    {Name: "example-read-0-suffix", Status: "non-voter", Healthy: true},
			"z":    {Address: "prefix-example-read-0.example.default.svc:8201", Status: "non-voter", Healthy: true},
		}, []string{first}, nil, ptr.To(int32(0))},
		{"missing reader health", servers{}, nil, []string{first}, nil},
		{"missing opaque health", servers{first: {Healthy: true}}, nil, []string{first, "opaque"}, nil},
		{"inconsistent server identities", servers{first: {Healthy: true}, "other": {ID: first, Status: "voter"}}, nil, []string{first}, nil},
		{"missing unrelated health", servers{}, nil, []string{"example-read-3"}, ptr.To(int32(0))},
		{"map key mismatch", servers{first: {ID: "opaque", Healthy: true}}, nil, []string{"opaque"}, nil},
		{"missing role", servers{first: {ID: first, Healthy: true}}, nil, nil, nil},
		{"conflicting role lists", servers{first: {ID: first, Healthy: true}}, []string{first}, []string{first}, nil},
		{"contradictory status", servers{first: {ID: first, Status: "voter", Healthy: true}}, nil, []string{first}, nil},
		{"different names", servers{first: {ID: first, Name: second, Healthy: true}}, nil, []string{first}, nil},
		{"duplicate claim", servers{
			"a": {Name: first, Healthy: true}, "b": {Name: first, Healthy: false},
		}, nil, []string{"a", "b"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := fakeMembershipRuntime{autopilot: &bao.RaftAutopilotStateResponse{
				Servers: tc.inventory, Voters: tc.voters, NonVoters: tc.nonVoters,
			}}
			state := &StatusState{}
			gatherReadReplicaAutopilotHealthState(t.Context(), logr.Discard(), runtime, c, state)
			require.Equal(t, tc.want != nil, state.ReadReplicaAutopilotKnown)
			require.Equal(t, ptr.Deref(tc.want, 0), state.ReadReplicaHealthyReplicas)
		})
	}
}

func TestReaderServingUsesOnlyOwnedRequestedPods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		change   func(*corev1.Pod)
		wantCall bool
	}{
		{"current", func(*corev1.Pod) {}, true},
		{"foreign controller", func(p *corev1.Pod) { p.OwnerReferences[0].UID = "other" }, false},
		{"stale readiness", func(p *corev1.Pod) { p.Generation = 4; p.Status.Conditions[0].ObservedGeneration = 3 }, false},
		{"missing condition", func(p *corev1.Pod) { p.Status.Conditions = nil }, false},
		{"no UID", func(p *corev1.Pod) { p.UID = "" }, false},
		{"terminated", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }, false},
		{"terminating", func(p *corev1.Pod) {
			p.DeletionTimestamp = ptr.To(metav1.Now())
			p.Finalizers = []string{"hold"}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sts := readerFixture()
			*sts.Spec.Replicas, sts.Status.Replicas = 3, 3
			p0, p1, p2 := readerPod(c, sts, 0), readerPod(c, sts, 1), readerPod(c, sts, 2)
			p0.Status.Conditions[0].Status = corev1.ConditionFalse
			tc.change(p1)
			lists := 0
			r := fake.NewClientBuilder().WithObjects(sts, p0, p1, p2).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, k client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
					lists++
					return k.List(ctx, obj, opts...)
				},
			}).Build()
			state := &StatusState{}
			ctx := t.Context()
			require.NoError(t, gatherReadReplicaSet(ctx, r, c, state))
			require.False(t, state.ReadReplicaReadinessKnown, "two of three could include the departing reader")
			gatherReadServingState(ctx, logr.Discard(), r, nil, c, state)
			require.Zero(t, lists, "no list just to populate status")
			var probes []string
			factory := func(_ context.Context, _ *api.OpenBaoCluster, name string) (PodObserver, error) {
				probes = append(probes, name)
				return fakePodObserver{podName: name, health: map[string]*bao.HealthStatus{name: {Initialized: true}}}, nil
			}
			gatherReadServingState(ctx, logr.Discard(), r, factory, c, state)
			require.Equal(t, 1, lists)
			require.Equal(t, tc.wantCall, state.ReadReplicaReadinessKnown)
			require.Equal(t, tc.wantCall, state.ReadServingKnown)
			require.Equal(t, tc.wantCall, state.ReadServingAvailable)
			if tc.wantCall {
				require.Equal(t, []string{p1.Name}, probes)
				require.EqualValues(t, 1, state.ReadReplicaReadyReplicas)
			} else {
				require.Empty(t, probes)
			}
		})
	}
}

func TestReaderServingRequiresCompleteNegativeEvidence(t *testing.T) {
	t.Parallel()
	c, sts := readerFixture()
	p0, p1 := readerPod(c, sts, 0), readerPod(c, sts, 1)
	r := fake.NewClientBuilder().WithObjects(sts, p0, p1).Build()
	for _, tc := range []struct {
		name             string
		health           *bao.HealthStatus
		known, available bool
	}{
		{"missing health", nil, false, false},
		{"both sealed", &bao.HealthStatus{Initialized: true, Sealed: true}, true, false},
		{"one available", &bao.HealthStatus{Initialized: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &StatusState{}
			require.NoError(t, gatherReadReplicaSet(t.Context(), r, c, state))
			factory := func(_ context.Context, _ *api.OpenBaoCluster, name string) (PodObserver, error) {
				return fakePodObserver{podName: name, health: map[string]*bao.HealthStatus{
					p0.Name: {Initialized: true, Sealed: true}, p1.Name: tc.health,
				}}, nil
			}
			gatherReadServingState(t.Context(), logr.Discard(), r, factory, c, state)
			require.True(t, state.ReadReplicaReadinessKnown)
			require.Equal(t, tc.known, state.ReadServingKnown)
			require.Equal(t, tc.available, state.ReadServingAvailable)
		})
	}
}

func TestReaderSourcesDoNotRequireEachOther(t *testing.T) {
	t.Parallel()
	c, _ := readerFixture()
	config := &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: []bao.RaftServer{{NodeID: "example-read-0"}}}}
	autopilot := &bao.RaftAutopilotStateResponse{Servers: map[string]bao.RaftAutopilotServerState{
		"example-read-0": {Status: "non-voter", Healthy: true},
	}}
	for _, tc := range []struct {
		name                string
		membership          MembershipRuntime
		registered, healthy bool
	}{
		{"no runtime", nil, false, false},
		{"only membership", fakeMembershipRuntime{config: config}, true, false},
		{"only Autopilot", fakeMembershipRuntime{autopilot: autopilot}, false, true},
		{"conflicting Raft", fakeMembershipRuntime{
			config: &bao.RaftConfigurationResponse{Config: bao.RaftConfiguration{Servers: []bao.RaftServer{
				{NodeID: "example-read-0"}, {NodeID: "example-read-0", Voter: true},
			}}}, autopilot: autopilot,
		}, false, true},
		{"conflicting Autopilot", fakeMembershipRuntime{
			config: config, autopilot: &bao.RaftAutopilotStateResponse{Servers: autopilot.Servers, Leader: "example-read-0"},
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := fake.NewClientBuilder().Build()
			state, err := (Dependencies{Reader: reader, MembershipRuntime: tc.membership}).GatherState(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.True(t, state.ReadReplicaReadinessKnown)
			require.Zero(t, state.ReadReplicaReadyReplicas)
			require.Equal(t, tc.registered, state.ReadReplicaMembershipKnown)
			require.Equal(t, tc.healthy, state.ReadReplicaAutopilotKnown)
		})
	}
	for _, spec := range []*api.ReadReplicaConfig{nil, {Replicas: 0}} {
		c.Spec.ReadReplicas = spec
		state := &StatusState{}
		m := fakeMembershipRuntime{config: config, autopilot: autopilot}
		require.NoError(t, gatherReadReplicaSet(t.Context(), fake.NewClientBuilder().Build(), c, state))
		gatherRaftMembershipState(t.Context(), logr.Discard(), m, c, state)
		gatherReadReplicaAutopilotHealthState(t.Context(), logr.Discard(), m, c, state)
		require.Equal(t, &StatusState{ReadReplicaReadinessKnown: true}, state)
	}
}

func publishedReaderFixture() (*api.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod, *corev1.Pod) {
	c, set := readerFixture()
	c.Generation = 8
	const image = "test/openbao:2.6.4"
	set.Annotations[constants.AnnotationClusterGeneration] = "8"
	set.Annotations[constants.AnnotationResolvedMainImage] = image
	set.Status.UpdateRevision, set.Status.CurrentRevision, set.Status.UpdatedReplicas = "edited", "edited", 2
	set.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	p0, p1 := readerPod(c, set, 0), readerPod(c, set, 1)
	for _, p := range []*corev1.Pod{p0, p1} {
		p.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.UpdateRevision
		p.Spec = *set.Spec.Template.Spec.DeepCopy()
	}
	return c, set, p0, p1
}

func TestReaderTemplateFollowsPublishedRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(*appsv1.StatefulSet, *corev1.Pod)
		current bool
	}{
		{"adopted", func(*appsv1.StatefulSet, *corev1.Pod) {}, true},
		{"reader edit waiting for publication", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Annotations[constants.AnnotationClusterGeneration] = "7" }, false},
		{"generation missing", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			delete(s.Annotations, constants.AnnotationClusterGeneration)
		}, false},
		{"partial update", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Status.UpdatedReplicas = 1 }, false},
		{"rolling", func(s *appsv1.StatefulSet, _ *corev1.Pod) { s.Status.CurrentRevision = "before" }, false},
		{"withdrawn reader still present", func(s *appsv1.StatefulSet, _ *corev1.Pod) { *s.Spec.Replicas = 3; s.Status.Replicas = 3 }, false},
		{"ready on prior revision", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Labels[appsv1.StatefulSetRevisionLabel] = "before" }, false},
		{"unexpected image", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Spec.Containers[0].Image = "test/openbao:2.6.3" }, false},
		{"missing owner proof", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences = nil }, false},
		{"noncanonical ordinal", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Name += "0" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, sts, p0, p1 := publishedReaderFixture()
			tc.change(sts, p1)
			k := fake.NewClientBuilder().WithObjects(sts, p0, p1).Build()
			state, err := (Dependencies{Reader: k}).GatherState(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			applyAllConditions(c, state, nil, metav1.Now())
			got := findCondition(t, c, "ReadReplicaTemplateCurrent")
			require.Equal(t, tc.current, got.Status == metav1.ConditionTrue, got.Message)
			require.Equal(t, c.Generation, got.ObservedGeneration)
			if tc.current {
				require.Equal(t, "AllReadReplicasUpdated", got.Reason)
			}
		})
	}
}

func TestReaderWithdrawalAndSharedCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                           string
		desired, published, running    int32
		bound, installed, empty, cache bool
	}{
		{"single voter", -1, -1, 0, false, false, true, false},
		{"verified empty", 0, 0, 0, false, false, true, false},
		{"new reader", 1, -1, 0, false, false, false, true},
		{"running reader", 2, 2, 2, false, true, false, true},
		{"upgrade retains reader", 0, 0, 0, true, false, false, true},
		{"removing last reader", -1, 0, 1, false, true, false, true},
		{"disable in progress", 0, 2, 2, false, false, false, true},
		{"recovery unresolved", -1, -1, 0, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, set := readerFixture()
			c.Spec.TLS = newACMECacheReadinessTestCluster().Spec.TLS
			c.Generation, c.Spec.Replicas = 8, 1
			if tc.desired < 0 {
				c.Spec.ReadReplicas = nil
			} else {
				c.Spec.ReadReplicas.Replicas = tc.desired
			}
			if tc.bound {
				c.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "accepted", Inputs: &api.RollingUpgradeInputs{Replicas: 1, ReadReplicas: 1}}
			}
			if tc.installed {
				c.Status.EnsureInstallation().Readers = &api.InstalledPool{StatefulSetUID: string(set.UID)}
			}
			b := fake.NewClientBuilder()
			if tc.published >= 0 {
				*set.Spec.Replicas = tc.published
				set.Status.Replicas, set.Status.ReadyReplicas = tc.running, tc.running
				b.WithObjects(set)
			}
			k := b.Build()
			state, err := (Dependencies{Reader: k}).GatherState(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Equal(t, tc.cache, state.sharedACMECacheRequirement(c) == metav1.ConditionTrue)
			applyAllConditions(c, state, nil, metav1.Now())
			got := findCondition(t, c, "ReadReplicaTemplateCurrent")
			if tc.desired == 0 && tc.running > 0 && tc.running == tc.published {
				require.Equal(t, metav1.ConditionFalse, got.Status)
			}
			require.Equal(t, tc.empty, got.Status == metav1.ConditionTrue, got.Message)
			if tc.empty {
				require.Equal(t, "ReadReplicasDisabled", got.Reason)
			}
		})
	}
}

func TestReaderTemplateRequiresOnePublication(t *testing.T) {
	t.Parallel()
	c, set, p0, p1 := publishedReaderFixture()
	cached := fake.NewClientBuilder().WithObjects(set, p0, p1).Build()
	for _, tc := range []struct {
		name  string
		after func(client.Object) error
	}{
		{"replacement", func(o client.Object) error { o.SetUID("replacement"); return nil }},
		{"publication changed", func(o client.Object) error { o.SetResourceVersion("new"); return nil }},
		{"lost read", func(client.Object) error { return errors.New("unavailable") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			direct := fake.NewClientBuilder().WithObjects(set, p0, p1).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, k client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
					if err := k.Get(ctx, key, o, opts...); err != nil {
						return err
					}
					if key.Name == set.Name {
						reads++
						if reads == 2 {
							return tc.after(o)
						}
					}
					return nil
				},
			}).Build()
			state, err := (Dependencies{Reader: cached, PoolReader: direct}).GatherState(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Equal(t, 2, reads)
			require.False(t, state.ReadReplicaReadinessKnown)
			require.Equal(t, metav1.ConditionUnknown, state.readerTemplateCondition(c, 2).Status)
		})
	}
	c.Status.EnsureInstallation().Readers = &api.InstalledPool{StatefulSetUID: "retired"}
	state, err := (Dependencies{Reader: cached, PoolReader: cached}).GatherState(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, metav1.ConditionUnknown, state.readerTemplateCondition(c, 2).Status, "recovery has not bound the new reader set")
}

func TestReaderTemplateRetainsAcceptedStartupProbe(t *testing.T) {
	t.Parallel()
	c, set, p0, p1 := publishedReaderFixture()
	// Recovery finishes the bound publication with the voter probe budget.
	// Its generation alone cannot confirm a later edit to that budget.
	set.Spec.Template.Spec.Containers[0].StartupProbe = &corev1.Probe{FailureThreshold: 120}
	p0.Spec, p1.Spec = *set.Spec.Template.Spec.DeepCopy(), *set.Spec.Template.Spec.DeepCopy()
	c.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	c.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "accepted", Inputs: &api.RollingUpgradeInputs{Replicas: 3, ReadReplicas: 2}}
	k := fake.NewClientBuilder().WithObjects(set, p0, p1).Build()
	check := func(want metav1.ConditionStatus) {
		t.Helper()
		state, err := (Dependencies{Reader: k}).GatherState(t.Context(), logr.Discard(), c)
		require.NoError(t, err)
		require.Equal(t, want, state.readerTemplateCondition(c, 2).Status)
	}
	check(metav1.ConditionFalse)
	c.Status.Upgrade = nil
	check(metav1.ConditionFalse)
	c.Spec.Probes.Startup.FailureThreshold = 120
	check(metav1.ConditionTrue)
}

func TestReaderTemplateWithIncompleteEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		list func(*corev1.PodList) error
	}{
		{"failed list", func(*corev1.PodList) error { return errors.New("list unavailable") }},
		{"partial list", func(p *corev1.PodList) error { p.Continue = "next"; return nil }},
		{"missing ordinal", func(p *corev1.PodList) error { p.Items = p.Items[1:]; return nil }},
		{"list reports more results", func(p *corev1.PodList) error { p.RemainingItemCount = ptr.To(int64(1)); return nil }},
		{"unconfirmed identity", func(p *corev1.PodList) error { p.Items[0].UID = ""; return nil }},
		{"ambiguous identity", func(p *corev1.PodList) error { p.Items[1].UID = p.Items[0].UID; return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, set, p0, p1 := publishedReaderFixture()
			k := fake.NewClientBuilder().WithObjects(set, p0, p1).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, k client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
					if err := k.List(ctx, obj, opts...); err != nil {
						return err
					}
					if pods, ok := obj.(*corev1.PodList); ok && len(pods.Items) > 0 {
						return tc.list(pods)
					}
					return nil
				},
			}).Build()
			state, err := (Dependencies{Reader: k}).GatherState(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.True(t, state.ReadReplicaReadinessKnown)
			require.EqualValues(t, 2, state.ReadReplicaReadyReplicas)
			require.Equal(t, metav1.ConditionUnknown, state.readerTemplateCondition(c, 2).Status)
		})
	}
}

func TestACMECacheUnknownReaderTopology(t *testing.T) {
	t.Parallel()
	c := newProductionReadyHardenedCluster()
	c.Spec.TLS = newACMECacheReadinessTestCluster().Spec.TLS
	c.Spec.Replicas = 1
	c.Spec.ReadReplicas = nil
	c.Status.Conditions = []metav1.Condition{{Type: string(ACMEIntegrationReady), Status: metav1.ConditionTrue}}
	name := resourceidentity.ReadReplicaStatefulSetName(c)
	k := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, k client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == name {
				return errors.New("read unavailable")
			}
			return k.Get(ctx, key, obj, opts...)
		},
	}).Build()
	state, err := (Dependencies{Reader: k}).GatherState(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	got, applies := state.EvaluateACMECacheReadiness(t.Context(), k, c)
	require.True(t, applies)
	require.Equal(t, metav1.ConditionUnknown, got.Status)
	require.Equal(t, reasonUnknown, got.Reason)
	ACMECacheReady.Apply(c, got)
	require.NotEqual(t, metav1.ConditionTrue, state.evaluateProductionReady(c, nil, nil).Status)
	require.Equal(t, metav1.ConditionUnknown, state.readerTemplateCondition(c, 0).Status)
	// A requested second voter independently establishes the requirement.
	c.Spec.Replicas = 2
	got, applies = state.EvaluateACMECacheReadiness(t.Context(), k, c)
	require.True(t, applies)
	require.Equal(t, reasonACMECacheNotConfigured, got.Reason)
}
