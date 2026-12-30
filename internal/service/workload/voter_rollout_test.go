package workload

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	staleImageAnnotation  = "stale image annotation"
	otherVoterOwner       = "other"
	rolloutNewRevision    = "new"
	freshVoterContact     = "500us"
	requestedVoterVersion = "2.7.2"
)

type voterMembershipStub struct {
	configuration *portopenbao.RaftConfigurationResponse
	state         *portopenbao.RaftAutopilotStateResponse
	onRead        func(string, *openbaov1alpha1.OpenBaoCluster)
}

func (s *voterMembershipStub) ReadRaftConfiguration(_ context.Context, _ logr.Logger, c *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error) {
	if s.onRead != nil {
		s.onRead("configuration", c)
	}
	return s.configuration, nil
}
func (s *voterMembershipStub) ReadRaftAutopilotState(_ context.Context, _ logr.Logger, c *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error) {
	if s.onRead != nil {
		s.onRead("autopilot", c)
	}
	return s.state, nil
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

func voterTemplateFixture(t *testing.T) (*Manager, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *voterMembershipStub) {
	t.Helper()
	cluster := newMinimalCluster("bao", "ns")
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Generation = 1
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "ns", UID: "set", Generation: 1,
		Annotations:     map[string]string{constants.AnnotationVoterRolloutTemplate: "template"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3)), UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(2))}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: "old"}}}}},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, CurrentRevision: "old", UpdateRevision: rolloutNewRevision}}
	objects := []client.Object{cluster, sts}
	observer := healthyVoterMembership(sts.Name)
	for ordinal := 0; ordinal < 3; ordinal++ {
		name, revision := fmt.Sprintf("bao-%d", ordinal), "old"
		if ordinal == 2 {
			revision = rolloutNewRevision
		}
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name),
			Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: revision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec:   *sts.Spec.Template.Spec.DeepCopy(),
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}})
	}
	c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objects...).Build()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	return NewManager(c, testScheme, "").WithRaftMembershipReader(observer), cluster, sts, observer
}

func TestVoterTemplateRolloutHoldsLaggingReadyPodAcrossControllerRestart(t *testing.T) {
	m, cluster, sts, observer := voterTemplateFixture(t)
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex = 100
	peer.Healthy = false
	observer.state.Servers["bao-2"] = peer
	check := func(manager *Manager) {
		result, err := manager.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	}
	check(m)
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	peer.LastIndex = 2000
	peer.Healthy = true
	observer.state.Servers["bao-2"] = peer
	check(m)
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
	restarted := NewManager(m.client, testScheme, "").WithRaftMembershipReader(observer)
	check(restarted)
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "cached pre-restart health must not release another voter")
	peer.LastContact = freshVoterContact
	observer.state.Servers["bao-2"] = peer
	check(restarted)
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

// The StatefulSet controller can update status immediately after the
// partition write, making the following template apply conflict.
func TestVoterFreezeSurvivesPublicationConflict(t *testing.T) {
	m, cluster, sts, observer := voterTemplateFixture(t)
	sts.Status.UpdateRevision = sts.Status.CurrentRevision
	sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 3, 3, 3, 3
	require.NoError(t, m.client.Status().Update(t.Context(), sts))
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Status.CurrentVersion
	sts.Spec.UpdateStrategy = portworkload.PartitionedStrategy(sts, 3)
	require.NoError(t, m.client.Update(t.Context(), sts))
	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: "bao-2"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	require.NoError(t, m.client.Update(t.Context(), pod))
	cluster.Spec.Version = requestedVoterVersion
	cluster.Generation++
	for _, contact := range []string{"1ms", freshVoterContact} {
		for name, peer := range observer.state.Servers {
			peer.LastContact = contact
			observer.state.Servers[name] = peer
		}
		_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
	}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 3, portworkload.VoterPartition(sts), "ordinary activation must leave an unfinished freeze for publication")
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutObservation])
}

func TestVoterTemplateRolloutFinishesBeforePublishingRequestedVersion(t *testing.T) {
	m, cluster, sts, observer := voterTemplateFixture(t)
	cluster.Spec.Version = requestedVoterVersion
	cluster.Generation++
	_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = freshVoterContact
	observer.state.Servers["bao-2"] = peer
	_, err = m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "a pending version request must let the previous template finish")
}

func TestVoterTemplateRolloutIgnoresVersionPrefix(t *testing.T) {
	tests := []struct {
		name          string
		specVersion   func(current string) string
		wantPartition int32
	}{
		{name: "configuration change with v-prefixed version rolls out", specVersion: func(current string) string { return "v" + current }, wantPartition: 1},
		{name: "version change waits for AdminOps", specVersion: func(string) string { return requestedVoterVersion }, wantPartition: 2},
		{name: "build metadata change waits for AdminOps", specVersion: func(current string) string { return current + "+build.1" }, wantPartition: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, observer := voterTemplateFixture(t)
			cluster.Spec.Version = tt.specVersion(cluster.Status.CurrentVersion)
			sts.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(cluster.Generation, 10)
			require.NoError(t, m.client.Update(t.Context(), sts))
			_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			peer := observer.state.Servers["bao-2"]
			peer.LastContact = freshVoterContact
			observer.state.Servers["bao-2"] = peer
			_, err = m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, tt.wantPartition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

// A failed publication can replay the same hold. Reuse that hold only
// after confirming that the observed StatefulSet still exists unchanged.
func TestVoterHoldReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action voterPublicationAction
	}{
		{"partition", freezeVoterPartition},
		{"promotion", deferVoterPromotion},
		{"retry", holdVoterRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			ctx := t.Context()
			writes := 0
			m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			apply := func() error {
				_, err := m.applyVoterHold(ctx, cluster, readVoterTemplate(sts), sts.DeepCopy(), "next", tc.action)
				return err
			}
			require.NoError(t, apply())
			require.Equal(t, 1, writes)
			held := sts.DeepCopy()
			require.NoError(t, apply())
			require.Equal(t, 1, writes, "replaying an observed hold must not patch the same strategy or markers")
			require.Equal(t, held, sts)

			newer := held.DeepCopy()
			newer.Annotations["example.org/change"] = "another writer"
			require.NoError(t, m.client.Update(ctx, newer))
			require.True(t, apierrors.IsConflict(apply()))
			require.Equal(t, 1, writes, "a stale decision must not attempt a patch")
			require.Equal(t, held, sts)
		})
	}
}

func TestRefreshVoterPreparationRechecksSourceAndReservation(t *testing.T) {
	t.Parallel()
	m, cluster, sts, _ := voterTemplateFixture(t)
	ctx := t.Context()
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder,
	}
	cluster.Status.SetRollingPreparation(&openbaov1alpha1.RollingPreparation{Attempt: "current", PoolUID: string(sts.UID)})
	require.NoError(t, m.client.Update(ctx, cluster))
	refresh := func(observed *openbaov1alpha1.OpenBaoCluster) (string, error) {
		return m.applyVoterHold(ctx, observed, readVoterTemplate(sts), sts.DeepCopy(), "next", refreshVoterPreparation)
	}
	before := sts.DeepCopy()
	_, err := refresh(cluster)
	require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending, "one voter already uses the new revision")

	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	require.NoError(t, m.client.Update(ctx, pod))
	stale := cluster.DeepCopy()
	stale.Status.RollingPreparation().Attempt = "earlier-attempt"
	_, err = refresh(stale)
	require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
	stale = cluster.DeepCopy()
	stale.Status.OperationLock = nil
	_, err = refresh(stale)
	require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
	require.Equal(t, before, sts)

	marker, err := refresh(cluster)
	require.NoError(t, err)
	require.Equal(t, "next", marker)
	require.Equal(t, *sts.Spec.Replicas, portworkload.VoterPartition(sts))
}

func TestDeferredVoterRepairPreservesConflict(t *testing.T) {
	t.Parallel()
	m, cluster, sts, _ := voterTemplateFixture(t)
	ctx := t.Context()
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(*sts.Spec.Replicas)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "published"
	sts.Annotations[constants.AnnotationVoterPreviousImage] = "original"
	require.NoError(t, m.client.Update(ctx, sts))
	stale := sts.DeepCopy()
	activate := func(observed *appsv1.StatefulSet) error {
		_, err := m.applyVoterHold(ctx, cluster, readVoterTemplate(observed), observed.DeepCopy(), "later", activateDeferredVoterTemplate)
		return err
	}

	// A full same-version partition protects retries but must still allow repair.
	require.ErrorIs(t, activate(sts), portworkload.ErrVoterTemplateRolloutPending)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, "published", sts.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Equal(t, "published", sts.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.NotContains(t, sts.Annotations, constants.AnnotationVoterPreviousImage)
	err := activate(stale)
	require.True(t, apierrors.IsConflict(err), "stale activation returned %v", err)
	require.NotErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
}

func TestPrepareVoterTemplateLocksBeforeChangingTemplate(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	require.NoError(t, m.client.Status().Update(t.Context(), sts))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = rolloutNewRevision
	err := m.prepareVoterTemplateRollout(t.Context(), cluster, StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}, sts, desired)
	require.NoError(t, err)
	stored := &appsv1.StatefulSet{}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), stored))
	require.EqualValues(t, 3, *stored.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, "old", stored.Spec.Template.Spec.Containers[0].Image, "the partition lock must precede the template write")
	require.NotEmpty(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate])
}

func TestConcurrentVoterTemplateKeepsCurrentPartitionAndConfig(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + "-config", Namespace: cluster.Namespace}, Data: map[string]string{"config.hcl": "current"}}
	require.NoError(t, m.client.Create(t.Context(), config))
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	err := m.EnsureStatefulSet(t.Context(), logr.Discard(), cluster, "next", spec)
	require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "raising the partition could recreate an upgraded Pod from the previous revision")
	require.Equal(t, "old", sts.Spec.Template.Spec.Containers[0].Image)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(config), config))
	require.Equal(t, "current", config.Data["config.hcl"], "restarting Pods must retain the current rollout's config")
}

func TestPrepareVoterTemplateWaitsForControllerToObservePreviousTemplate(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	// Revision counters can still look converged before the StatefulSet
	// controller observes the template that was just published.
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.ObservedGeneration = 0
	require.NoError(t, m.client.Status().Update(t.Context(), sts))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = rolloutNewRevision
	err := m.prepareVoterTemplateRollout(t.Context(), cluster, StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}, sts, desired)
	require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestPrepareVoterTemplateDetectsRemovedFields(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	require.NoError(t, m.client.Status().Update(t.Context(), sts))
	sts.Spec.Template.Annotations = map[string]string{"example.com/retired": "value"}
	require.NoError(t, m.client.Update(t.Context(), sts))
	desired := sts.DeepCopy()
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = desired.Annotations[constants.AnnotationVoterRolloutTemplate]
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	require.NoError(t, m.client.Update(t.Context(), sts))
	desired = sts.DeepCopy()
	desired.Spec.Template.Annotations = nil
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestPrepareVoterTemplatePreservesIdleBlueGreenTransition(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	require.NoError(t, m.client.Update(t.Context(), sts))
	desired := sts.DeepCopy()
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.reconcileStatefulSetUpdateStrategy(t.Context(), logr.Discard(), cluster, spec.Pool, sts))
	require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = desired.Annotations[constants.AnnotationVoterRolloutTemplate]
	require.NoError(t, m.client.Update(t.Context(), sts))
	result, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestVoterTemplateRolloutHoldsWithoutAuthenticatedObserver(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	m.WithRaftMembershipReader(nil)
	recorder := events.NewFakeRecorder(1)
	m.WithRecorder(recorder)
	result, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	select {
	case event := <-recorder.Events:
		require.Contains(t, event, constants.ReasonVoterRolloutWaiting)
		require.Contains(t, event, "authenticated Raft membership observer is unavailable")
	default:
		t.Fatal("missing actionable rollout hold event")
	}
}

func TestVoterTemplateRolloutDoesNotAdvanceWhilePausedOrInBreakGlass(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Spec.Paused = paused
			if !paused {
				cluster.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true, Nonce: "pending-ack"}
			}
			result, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

func TestSingleVoterRejectsRetargetDuringLegacyUpgrade(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Spec.Replicas = 1
	cluster.Spec.Version = "2.7.3"
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{ExecutionID: "older", TargetVersion: "2.6.2"}
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	require.ErrorIs(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired), portworkload.ErrVoterTemplateRolloutPending)
}

func TestVersionPrefixLocksSingleVoterBeforeImagePublication(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	cluster.Spec.Replicas = 1
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	sts.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Status.CurrentVersion)
	require.NoError(t, m.client.Update(t.Context(), sts))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.reconcileStatefulSetUpdateStrategy(t.Context(), logr.Discard(), cluster, spec.Pool, sts))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.NotEqual(t, desired.Spec.Template.Spec.Containers[0].Image, sts.Spec.Template.Spec.Containers[0].Image)
}

func TestVersionPrefixDoesNotReleaseImageRollout(t *testing.T) {
	m, cluster, sts, observer := voterTemplateFixture(t)
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	sts.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(cluster.Generation, 10)
	sts.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	require.NoError(t, m.client.Update(t.Context(), sts))
	for _, contact := range []string{"1ms", freshVoterContact} {
		peer := observer.state.Servers["bao-2"]
		peer.LastContact = contact
		observer.state.Servers["bao-2"] = peer
		_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
	}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestVersionPrefixGuardsTemplateWhenAddingVoters(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	cluster.Spec.Replicas = 3
	cluster.Spec.Image = sts.Spec.Template.Spec.Containers[0].Image
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	require.NoError(t, m.client.Update(t.Context(), sts))
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	require.NoError(t, m.client.Status().Update(t.Context(), sts))

	desired := sts.DeepCopy()
	desired.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
	desired.Spec.Template.Annotations = map[string]string{"example.org/change": "new"}
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: cluster.Spec.Replicas}
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.reconcileStatefulSetUpdateStrategy(t.Context(), logr.Discard(), cluster, spec.Pool, sts))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.EqualValues(t, 1, *sts.Spec.Replicas)
	require.NotContains(t, sts.Spec.Template.Annotations, "example.org/change")
	require.NotEqual(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], desired.Annotations[constants.AnnotationVoterRolloutTemplate])
}

func TestVersionPrefixRetainedVoterScaleUp(t *testing.T) {
	const (
		imageOnly            = "image only"
		interruptedExpansion = "interrupted expansion"
		rollingHold          = "rolling prefix hold"
	)
	for _, name := range []string{
		"same image", "changed template", "changed template and owner", "different voter image", "another owner",
		"missing voter", "terminating voter", "missing image", "missing target", "retry hold", "repair in progress",
		"published image", "unexpected revision", staleImageAnnotation,
		imageOnly, interruptedExpansion, rollingHold,
	} {
		t.Run(name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			sts.Spec.Replicas = ptr.To(int32(1))
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
			pod := &corev1.Pod{}
			ctx := t.Context()
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}, pod))
			switch name {
			case imageOnly, interruptedExpansion, rollingHold:
				cluster.Spec.Version = cluster.Status.CurrentVersion
				if name == interruptedExpansion {
					sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(cluster.Spec.Replicas)
				}
				if name == rollingHold {
					sts.Annotations[constants.AnnotationVoterPrefixHold] = string(sts.UID)
				}
			case "published image", "unexpected revision", staleImageAnnotation:
				sts.Spec.Template.Spec.Containers[0].Image = "next"
				sts.Annotations[constants.AnnotationResolvedMainImage] = "next"
				if name == "unexpected revision" {
					pod.Labels[appsv1.StatefulSetRevisionLabel] = "unrelated"
					require.NoError(t, m.client.Update(ctx, pod))
				}
				if name == staleImageAnnotation {
					sts.Annotations[constants.AnnotationResolvedMainImage] = pod.Spec.Containers[0].Image
				}
			case "different voter image":
				pod.Spec.Containers[0].Image = "openbao/openbao:replacement"
				require.NoError(t, m.client.Update(ctx, pod))
			case "another owner", "changed template and owner":
				pod.OwnerReferences[0].UID = otherVoterOwner
				require.NoError(t, m.client.Update(ctx, pod))
			case "missing voter":
				require.NoError(t, m.client.Delete(ctx, pod))
			case "terminating voter":
				pod.Finalizers = []string{"example.org/hold"}
				require.NoError(t, m.client.Update(ctx, pod))
				require.NoError(t, m.client.Delete(ctx, pod))
			case "missing image":
				sts.Spec.Template.Spec.Containers[0].Image = ""
			case "retry hold":
				sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			case "repair in progress":
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = "blocked-template"
			}
			require.NoError(t, m.client.Update(ctx, sts))
			desired := sts.DeepCopy()
			desired.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
			switch name {
			case "changed template", "changed template and owner", imageOnly, interruptedExpansion, rollingHold:
				desired.Spec.Template.Spec.Containers[0].Image = "openbao/openbao:replacement"
			case "missing target":
				desired.Spec.Template.Spec.Containers[0].Image = ""
			}
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: cluster.Spec.Replicas}
			partition := portworkload.VoterPartition(sts)
			err := m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, desired)
			switch name {
			case "same image", imageOnly:
				require.NoError(t, err)
				require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			case "changed template", "published image":
				require.NoError(t, err)
				partition = cluster.Spec.Replicas
				require.NotEmpty(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate])
				require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			default:
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
				require.Equal(t, sts.Annotations, desired.Annotations)
			}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, partition, portworkload.VoterPartition(sts))
			require.EqualValues(t, 1, *sts.Spec.Replicas)
		})
	}
}

func TestVersionPrefixReviseHeldImage(t *testing.T) {
	const editHeldDigest = "edit held digest"
	for _, change := range []string{
		"restore", "retarget", editHeldDigest, "scale again", "withdraw prefix only", "missing voter",
		"foreign voter", "different revision", "mixed images", staleImageAnnotation,
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
			require.NoError(t, m.client.Update(ctx, sts))
			sts.Status.UpdateRevision = sts.Status.CurrentRevision
			require.NoError(t, m.client.Status().Update(ctx, sts))
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
			original := sts.Spec.Template.Spec.Containers[0].Image
			desired := sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = "pending"
			require.NoError(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, desired))
			require.EqualValues(t, 3, portworkload.VoterPartition(sts))
			held := desired.Annotations[constants.AnnotationVoterRolloutTemplate]
			require.Contains(t, held, deferredVoterTemplate)
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = held
			if change == editHeldDigest {
				cluster.Spec.Image = ""
				cluster.Spec.Version = cluster.Status.CurrentVersion
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
				sts.Annotations[constants.AnnotationVoterDigestSource] = fmt.Sprintf("openbao/openbao@sha256:%064x", 1)
			}
			sts.Spec.Template = desired.Spec.Template
			sts.Annotations[constants.AnnotationResolvedMainImage] = sts.Spec.Template.Spec.Containers[0].Image
			if change == staleImageAnnotation {
				sts.Annotations[constants.AnnotationResolvedMainImage] = original
			}
			require.NoError(t, m.client.Update(ctx, sts))
			sts.Status.UpdateRevision = rolloutNewRevision
			sts.Status.ObservedGeneration = sts.Generation
			require.NoError(t, m.client.Status().Update(ctx, sts))

			pod := &corev1.Pod{}
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, pod))
			pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
			cluster.Generation++
			desired = sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = original
			switch change {
			case editHeldDigest:
				desired.Spec.Template = *sts.Spec.Template.DeepCopy()
				desired.Spec.Template.Spec.Containers[0].Args = []string{"server"}
			case "retarget", "withdraw prefix only":
				desired.Spec.Template.Spec.Containers[0].Image = "replacement"
				if change == "withdraw prefix only" {
					cluster.Spec.Version = cluster.Status.CurrentVersion
				}
			case "scale again":
				cluster.Spec.Replicas = 5
				desired.Spec.Template.Spec.Containers[0].Image = sts.Spec.Template.Spec.Containers[0].Image
			case "foreign voter":
				pod.OwnerReferences[0].UID = otherVoterOwner
			case "different revision":
				pod.Labels[appsv1.StatefulSetRevisionLabel] = rolloutNewRevision
			case "mixed images":
				pod.Spec.Containers[0].Image = sts.Spec.Template.Spec.Containers[0].Image
			}
			if change == "missing voter" {
				require.NoError(t, m.client.Delete(ctx, pod))
			} else {
				require.NoError(t, m.client.Update(ctx, pod))
			}
			err := m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, desired)
			partition := int32(3)
			switch change {
			case "restore":
				require.NoError(t, err)
				require.NotContains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate,
					"an earlier BlueGreen upgrade does not own this rolling partition")
			case "retarget", "scale again", editHeldDigest:
				require.NoError(t, err)
				partition = cluster.Spec.Replicas
				require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			default:
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, partition, portworkload.VoterPartition(sts))
			require.Equal(t, held, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
			require.Empty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])
		})
	}
}

func TestVersionPrefixSingleVoterWithdrawal(t *testing.T) {
	for _, name := range []string{"withdrawn", "registered withdrawal", "prefix pending", "active upgrade", "operation lock", "old generation", "image change", "another owner", "retry hold", "pending scale"} {
		t.Run(name, func(t *testing.T) {
			m, c, sts, _ := voterTemplateFixture(t)
			c.Spec.Replicas = 1
			sts.Spec.Replicas = ptr.To(int32(1))
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
			sts.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(c.Generation, 10)
			delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
			switch name {
			case "registered withdrawal":
				c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{})
			case "prefix pending":
				c.Spec.Version = "v" + c.Status.CurrentVersion
			case "active upgrade":
				c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{CurrentPartition: 1}
			case "operation lock":
				c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade}
			case "old generation":
				c.Generation++
			case "image change":
				sts.Spec.Template.Spec.Containers[0].Image = "new"
			case "another owner":
				pod := &corev1.Pod{}
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}, pod))
				pod.OwnerReferences[0].UID = otherVoterOwner
				require.NoError(t, m.client.Update(t.Context(), pod))
			case "retry hold":
				sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			case "pending scale":
				c.Spec.Replicas = 3
			}
			require.NoError(t, m.client.Update(t.Context(), sts))
			_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			want := int32(1)
			if name == "withdrawn" || name == "registered withdrawal" {
				want = 0
			}
			require.Equal(t, want, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

func TestFailedUpgradeRetryPreservesSnapshotGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		version    string
		partition  int32
		keepFrozen bool
	}{
		{"prefix before release", "v2.7.1", 3, true},
		{"legacy digest before release", "2.7.1", 3, true},
		{"prefix after release", "v2.7.1", 2, false},
		{"legacy digest after release", "2.7.1", 2, false},
		{"different server version", "2.7.2", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.CurrentVersion = "2.7.1"
			cluster.Spec.Version = tc.version
			if tc.version == cluster.Status.CurrentVersion {
				cluster.Spec.Image = fmt.Sprintf("openbao/openbao@sha256:%064x", 2)
				sts.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
				sts.Annotations[constants.AnnotationVoterDigestSource] = fmt.Sprintf("openbao/openbao@sha256:%064x", 1)
			}
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion, CurrentPartition: 3,
				Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: "StepDownTimeout"},
			}
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = &tc.partition
			require.NoError(t, m.client.Update(t.Context(), sts))
			desired := sts.DeepCopy()
			desired.Spec.Template.Annotations = map[string]string{"config": "corrected"}
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
			require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			if tc.keepFrozen {
				require.EqualValues(t, 3, portworkload.VoterPartition(sts))
				require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
			} else {
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
				require.Equal(t, voterRetryHoldValue, sts.Annotations[constants.AnnotationVoterRetryHold])
			}
		})
	}
}

func TestVersionPrefixRemovalBeforeStatusCorrection(t *testing.T) {
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.CurrentVersion = requestedVoterVersion
	cluster.Spec.Image = ""
	cluster.Spec.Version = requestedVoterVersion
	cluster.Spec.Replicas = 1
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.ReadyReplicas, sts.Status.Replicas = 1, 1
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	declared := "v" + requestedVoterVersion
	old := constants.GetOpenBaoImage(declared)
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = declared
	sts.Annotations[constants.AnnotationResolvedMainImage] = old
	sts.Spec.Template.Spec.Containers[0].Image = old
	settled := sts.Status
	require.NoError(t, m.client.Update(t.Context(), sts))
	sts.Status = settled
	require.NoError(t, m.client.Status().Update(t.Context(), sts))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	for _, state := range []string{"observing configuration", "replacing voter", "default partition", "converting OnDelete", "waiting for readiness", "settled", "legacy default image"} {
		t.Run(state, func(t *testing.T) {
			live := sts.DeepCopy()
			switch state {
			case "legacy default image":
				delete(live.Annotations, constants.AnnotationVoterTemplateVersion)
			case "observing configuration":
				live.Status.ObservedGeneration--
			case "replacing voter":
				live.Status.UpdateRevision = "config-change"
			case "default partition":
				live.Status.UpdateRevision = "config-change"
				live.Spec.UpdateStrategy.RollingUpdate = nil
			case "converting OnDelete":
				live.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
				live.Status.ObservedGeneration--
			case "waiting for readiness":
				live.Status.ReadyReplicas = 0
			}
			require.ErrorIs(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, live, desired.DeepCopy()), portworkload.ErrVoterTemplateRolloutPending)
			require.Zero(t, portworkload.VoterPartition(live))
			require.Equal(t, old, portworkload.OpenBaoContainerImage(&live.Spec.Template.Spec))
			// A configuration repair that keeps the original image can proceed.
			repair := live.DeepCopy()
			repair.Spec.Template.Annotations = map[string]string{"config": "repaired"}
			require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, live, repair))
		})
	}
	// Once Status has recovered the old spelling, the normal upgrade path
	// must still lock the voter before publishing the new tag.
	cluster.Status.CurrentVersion = declared
	require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	require.Equal(t, old, sts.Spec.Template.Spec.Containers[0].Image)
}

func TestVersionPrefixRemovalDuringPartitionedConfiguration(t *testing.T) {
	for _, state := range []string{"before first replacement", "during replacement", "during repair"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, observer := voterTemplateFixture(t)
			cluster.Status.CurrentVersion = requestedVoterVersion
			cluster.Spec.Version, cluster.Spec.Replicas = requestedVoterVersion, 3
			cluster.Generation++
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = "v" + cluster.Spec.Version
			sts.Annotations[constants.AnnotationResolvedMainImage] = sts.Spec.Template.Spec.Containers[0].Image
			switch state {
			case "before first replacement":
				sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
			case "during repair":
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
				sts.Annotations[constants.AnnotationVoterTemplateRepair] = sts.Annotations[constants.AnnotationVoterRolloutTemplate]
			}
			require.NoError(t, m.client.Update(ctx, sts))
			pod := &corev1.Pod{}
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-2"}, pod))
			if state == "before first replacement" {
				pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
				require.NoError(t, m.client.Update(ctx, pod))
			}
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, m.client.Status().Update(ctx, pod))
			desired := sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
			before := sts.DeepCopy()
			require.ErrorIs(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, desired), portworkload.ErrVoterTemplateRolloutPending)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, before.Spec.UpdateStrategy, sts.Spec.UpdateStrategy)
			require.Equal(t, before.Annotations, sts.Annotations)
			if state == "during replacement" {
				// The pending edit must not take ownership away from the previous rollout.
				pod.Status.Conditions[0].Status = corev1.ConditionTrue
				require.NoError(t, m.client.Status().Update(ctx, pod))
				_, err := m.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
				require.NoError(t, err)
				peer := observer.state.Servers[pod.Name]
				peer.LastContact = freshVoterContact
				observer.state.Servers[pod.Name] = peer
				_, err = m.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
				require.NoError(t, err)
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
				require.EqualValues(t, 1, portworkload.VoterPartition(sts))
				require.Equal(t, before.Spec.Template, sts.Spec.Template)
			}
		})
	}
}

func TestVersionPrefixRemovalResumesStagedRepair(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.CurrentVersion = requestedVoterVersion
	original := "v" + requestedVoterVersion
	cluster.Spec.Version, cluster.Spec.Replicas = original, 3
	cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
	sts.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(original)
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = original
	sts.Annotations[constants.AnnotationResolvedMainImage] = sts.Spec.Template.Spec.Containers[0].Image
	require.NoError(t, m.client.Update(ctx, sts))
	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Status().Update(ctx, pod))

	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3}
	correction := sts.DeepCopy()
	correction.Spec.Template.Annotations = map[string]string{"example.com/config": "corrected"}
	require.NoError(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, correction))
	repair := correction.Annotations[constants.AnnotationVoterRolloutTemplate]
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, repair, sts.Annotations[constants.AnnotationVoterTemplateRepair])
	require.NotEqual(t, repair, sts.Annotations[constants.AnnotationVoterRolloutTemplate])

	// Stop after the OnDelete hold, before publishing the repaired template.
	cluster.Spec.Version = requestedVoterVersion
	cluster.Generation++
	request := correction.DeepCopy()
	request.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	request.Annotations[constants.AnnotationResolvedMainImage] = constants.GetOpenBaoImage(cluster.Spec.Version)
	request.Spec.Template.Spec.Containers[0].Image = request.Annotations[constants.AnnotationResolvedMainImage]
	require.True(t, portworkload.PrefixCorrectionPending(cluster, sts))
	t.Run("finish repair before switching from tags to Hardened", func(t *testing.T) {
		hardened := cluster.DeepCopy()
		hardened.Spec.Profile = openbaov1alpha1.ProfileHardened
		pinned := request.DeepCopy()
		pinned.Labels = map[string]string{constants.LabelOpenBaoDigestEnforcement: constants.LabelValueDigestEnforcementRequired}
		pinned.Spec.Template.Spec.Containers[0].Image = fmt.Sprintf("example.test/bao@sha256:%064x", 1)
		pinned.Annotations[constants.AnnotationResolvedMainImage] = pinned.Spec.Template.Spec.Containers[0].Image
		before := pinned.DeepCopy()
		require.ErrorIs(t, m.prepareVoterTemplateRollout(ctx, hardened, spec, sts.DeepCopy(), pinned), portworkload.ErrVoterTemplateRolloutPending)
		require.Equal(t, before, pinned)
		accepted := sts.DeepCopy()
		accepted.Labels = pinned.Labels
		_, err := preparePrefixCorrection(hardened, accepted, pinned)
		require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
		require.Equal(t, before, pinned)
		image := fmt.Sprintf("example.test/bao@sha256:%064x", 2)
		accepted.Annotations[constants.AnnotationResolvedMainImage] = image
		accepted.Spec.Template.Spec.Containers[0].Image = image
		// The old digest might have passed a different signing policy.
		for _, tc := range []struct {
			name    string
			profile openbaov1alpha1.Profile
			config  *openbaov1alpha1.ImageVerificationConfig
		}{
			{"default Hardened verification", openbaov1alpha1.ProfileHardened, nil},
			{"changed signing policy", openbaov1alpha1.ProfileHardened, &openbaov1alpha1.ImageVerificationConfig{Enabled: true, FailurePolicy: "Block", Subject: "current-signer"}},
			{"blocking Development verification", openbaov1alpha1.ProfileDevelopment, &openbaov1alpha1.ImageVerificationConfig{Enabled: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := cluster.DeepCopy()
				c.Spec.Profile, c.Spec.ImageVerification = tc.profile, tc.config
				next := pinned.DeepCopy()
				_, err := preparePrefixCorrection(c, accepted, next)
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
				require.Equal(t, before, next)
				// Re-requesting the image verified for this repair needs no substitution.
				same := accepted.DeepCopy()
				changed, err := preparePrefixCorrection(c, accepted, same)
				require.NoError(t, err)
				require.False(t, changed)
				require.Equal(t, accepted, same)
			})
		}
		warn := cluster.DeepCopy()
		warn.Spec.ImageVerification = &openbaov1alpha1.ImageVerificationConfig{Enabled: true, FailurePolicy: "Warn"}
		held, err := preparePrefixCorrection(warn, accepted, pinned)
		require.NoError(t, err)
		require.True(t, held)
		require.Equal(t, image, pinned.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, image, pinned.Annotations[constants.AnnotationResolvedMainImage])
		require.Equal(t, original, pinned.Annotations[constants.AnnotationVoterTemplateVersion])
	})
	resumed := request.DeepCopy()
	require.NoError(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, resumed))
	require.Equal(t, correction.Spec.Template, resumed.Spec.Template)
	require.Equal(t, original, resumed.Annotations[constants.AnnotationVoterTemplateVersion])
	require.Equal(t, sts.Annotations[constants.AnnotationResolvedMainImage], resumed.Annotations[constants.AnnotationResolvedMainImage])
	require.Equal(t, repair, resumed.Annotations[constants.AnnotationVoterRolloutTemplate])
	// Replaying the same request waits. An unready voter can need another
	// configuration edit before the original image can settle.
	sts.Spec.Template = resumed.Spec.Template
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = repair
	require.NoError(t, m.client.Update(ctx, sts))
	require.ErrorIs(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, request.DeepCopy()), portworkload.ErrVoterTemplateRolloutPending)
	cluster.Generation++
	second := request.DeepCopy()
	second.Spec.Template.Annotations["example.com/config"] = "corrected-again"
	require.NoError(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, second))
	require.Equal(t, correction.Spec.Template.Spec, second.Spec.Template.Spec)
	require.Equal(t, original, second.Annotations[constants.AnnotationVoterTemplateVersion])
	next := second.Annotations[constants.AnnotationVoterRolloutTemplate]
	require.NotEmpty(t, next)
	require.NotEqual(t, repair, next)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, next, sts.Annotations[constants.AnnotationVoterTemplateRepair])
	sts.Spec.Template = second.Spec.Template
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = next
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.Replicas, sts.Status.ReadyReplicas = 3, 3
	sts.Status.ObservedGeneration = sts.Generation
	cluster.Status.CurrentVersion = portworkload.SettledVoterVersion(cluster, sts, cluster.Status.CurrentVersion)
	require.Equal(t, original, cluster.Status.CurrentVersion)
	require.True(t, portworkload.PrefixChangesImage(cluster, sts, request))
}

func TestLegacyVoterDigestHandoff(t *testing.T) {
	old := fmt.Sprintf("index.docker.io/openbao/openbao@sha256:%064x", 1)
	target := fmt.Sprintf("index.docker.io/openbao/openbao@sha256:%064x", 2)
	for _, tc := range []struct {
		name                      string
		voters                    int32
		version, image, requested string
		hold, retained            bool
	}{
		{name: "unknown spelling", voters: 1, requested: target, hold: true},
		{name: "multiple voters", voters: 3, requested: target, hold: true},
		{name: "retained voter", voters: 1, requested: target, hold: true, retained: true},
		{name: "retained voters", voters: 3, requested: target, hold: true, retained: true},
		{name: "unchanged digest", voters: 1, requested: old},
		{name: "known spelling", voters: 1, version: requestedVoterVersion, requested: target},
		{name: "explicit image", voters: 1, image: target, requested: target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Spec.Image = tc.image
			cluster.Spec.Version, cluster.Status.CurrentVersion = requestedVoterVersion, requestedVoterVersion
			cluster.Spec.Replicas = tc.voters
			sts.Spec.Replicas = ptr.To(tc.voters)
			sts.Status.ReadyReplicas, sts.Status.Replicas = tc.voters, tc.voters
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
			if tc.retained {
				cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
				cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
				sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(tc.voters)
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + "prior"
				for i := range tc.voters {
					pod := &corev1.Pod{}
					require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf("bao-%d", i)}, pod))
					pod.Spec.Containers[0].Image = old
					pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
					require.NoError(t, m.client.Update(ctx, pod))
				}
			} else {
				sts.Status.CurrentRevision = sts.Status.UpdateRevision
			}
			sts.Annotations[constants.AnnotationResolvedMainImage] = old
			if tc.version != "" {
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = tc.version
			}
			sts.Spec.Template.Spec.Containers[0].Image = old
			settled := sts.Status
			require.NoError(t, m.client.Update(ctx, sts))
			sts.Status = settled
			require.NoError(t, m.client.Status().Update(ctx, sts))
			desired := sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = tc.requested
			desired.Annotations[constants.AnnotationResolvedMainImage] = tc.requested
			desired.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Image: tc.requested, Replicas: tc.voters}
			require.Equal(t, tc.hold, assessVoters(cluster, sts, spec).Upgrade(), "prepare the snapshot before a legacy handoff")
			require.NoError(t, m.prepareVoterTemplateRollout(ctx, cluster, spec, sts, desired))
			require.NoError(t, m.reconcileStatefulSetUpdateStrategy(ctx, logr.Discard(), cluster, spec.Pool, sts))
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, old, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
			require.Equal(t, tc.hold && !tc.retained, portworkload.HasVoterPrefixHold(sts))
			require.Equal(t, tc.retained, portworkload.RetainedBlueVoter(cluster, sts))
			if tc.hold {
				require.Equal(t, old, desired.Annotations[constants.AnnotationVoterDigestSource])
				require.Equal(t, tc.voters, portworkload.VoterPartition(sts))
				if tc.voters > 1 {
					require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
				}
			} else {
				require.Empty(t, desired.Annotations[constants.AnnotationVoterDigestSource])
				require.Zero(t, portworkload.VoterPartition(sts))
			}
		})
	}
}

func TestPendingLegacyVoterDigest(t *testing.T) {
	original := fmt.Sprintf("openbao/openbao@sha256:%064x", 1)
	target := fmt.Sprintf("openbao/openbao@sha256:%064x", 2)
	for _, tc := range []struct {
		name, pin, wantSource string
		partition             int32
		started               bool
	}{
		{name: "pin pending image", pin: target, partition: 3, wantSource: original},
		{name: "pin another image", pin: fmt.Sprintf("openbao/openbao@sha256:%064x", 3), partition: 3, wantSource: original},
		{name: "restore original", pin: original, partition: 3},
		{name: "upgrade checkpoint", pin: target, partition: 3, started: true},
		{name: "voter already released", pin: target, partition: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(tc.partition)
			sts.Spec.Template.Spec.Containers[0].Image = target
			sts.Annotations[constants.AnnotationResolvedMainImage] = target
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
			sts.Annotations[constants.AnnotationVoterDigestSource] = original

			cluster.Spec.Image = tc.pin
			if tc.started {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{TargetVersion: cluster.Spec.Version}
			}
			desired := sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = tc.pin
			desired.Annotations[constants.AnnotationResolvedMainImage] = tc.pin
			require.NoError(t, prepareLegacyVoterDigest(cluster, sts, desired))
			require.Equal(t, tc.wantSource, desired.Annotations[constants.AnnotationVoterDigestSource])
		})
	}
}

func TestInterruptedLegacyDigestHold(t *testing.T) {
	original := fmt.Sprintf("openbao/openbao@sha256:%064x", 1)
	target := fmt.Sprintf("openbao/openbao@sha256:%064x", 2)
	for _, tc := range []struct {
		name, hold, wantSource string
		partition              int32
	}{
		{name: "own full partition", hold: "set", partition: 3, wantSource: original},
		{name: "earlier StatefulSet", hold: "replaced", partition: 3},
		{name: "ordinary partition", partition: 3},
		{name: "partial rollout", hold: "set", partition: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Spec.Image = target
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(tc.partition)
			sts.Spec.Template.Spec.Containers[0].Image = original
			sts.Annotations[constants.AnnotationResolvedMainImage] = original
			sts.Annotations[constants.AnnotationVoterPrefixHold] = tc.hold
			desired := sts.DeepCopy()
			desired.Spec.Template.Spec.Containers[0].Image = target
			desired.Annotations[constants.AnnotationResolvedMainImage] = target
			require.NoError(t, prepareLegacyVoterDigest(cluster, sts, desired))
			require.Equal(t, tc.wantSource, desired.Annotations[constants.AnnotationVoterDigestSource])
		})
	}
}

func TestActivationRechecksWorkloadAfterRaft(t *testing.T) {
	m, cluster, sts, observer := voterTemplateFixture(t)
	ctx := t.Context()
	cluster.Spec.Replicas = 1 // The publication still has three voters.
	before := cluster.DeepCopy()
	var calls []string
	observer.onRead = func(operation string, request *openbaov1alpha1.OpenBaoCluster) {
		require.Same(t, cluster, request)
		require.Equal(t, before.Spec, request.Spec)
		calls = append(calls, operation)
	}
	held := fmt.Errorf("workload request changed")
	m.WithTopologyReader(func(_ context.Context, request *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error) {
		require.Same(t, cluster, request)
		require.Equal(t, before.Spec, request.Spec)
		calls = append(calls, "topology")
		return nil, held
	})
	_, err := m.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = freshVoterContact
	observer.state.Servers["bao-2"] = peer
	_, err = m.ReconcileVoterRollout(ctx, logr.Discard(), cluster)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.ErrorIs(t, err, held)
	require.Equal(t, []string{"configuration", "autopilot", "configuration", "autopilot", "topology"}, calls)
	require.Equal(t, before.Spec, cluster.Spec)
	require.EqualValues(t, 3, *sts.Spec.Replicas)
}
