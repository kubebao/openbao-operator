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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	staleImageAnnotation  = "stale image annotation"
	otherVoterOwner       = "other"
	rolloutNewRevision    = "new"
	freshVoterContact     = "500us"
	requestedVoterVersion = "2.7.2"
)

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

func TestVoterRolloutWaitsOnlyForVersionChange(t *testing.T) {
	tests := []struct {
		name          string
		specVersion   func(current string) string
		image         string
		wantPartition int32
	}{
		{name: "configuration change with v-prefixed version rolls out", specVersion: func(current string) string { return "v" + current }, wantPartition: 1},
		{name: "new image at the same version rolls out", specVersion: func(current string) string { return current }, image: "rebuilt", wantPartition: 1},
		{name: "version change waits for AdminOps", specVersion: func(string) string { return requestedVoterVersion }, wantPartition: 2},
		{name: "build metadata change waits for AdminOps", specVersion: func(current string) string { return current + "+build.1" }, wantPartition: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, observer := voterTemplateFixture(t)
			cluster.Spec.Version = tt.specVersion(cluster.Status.CurrentVersion)
			sts.Annotations[constants.AnnotationClusterGeneration] = strconv.FormatInt(cluster.Generation, 10)
			if tt.image != "" {
				cluster.Spec.Image, sts.Spec.Template.Spec.Containers[0].Image = tt.image, tt.image
				updated := &corev1.Pod{}
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: "bao-2"}, updated))
				updated.Spec.Containers[0].Image = tt.image
				require.NoError(t, m.client.Update(t.Context(), updated))
			}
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
	require.True(t, portworkload.ValidVoterFingerprint(desired.Annotations[constants.AnnotationVoterRolloutTemplate]), "a new image at the same version is an ordinary rollout")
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
	cluster.Spec.Version = servingTestVersion
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{ExecutionID: "older", TargetVersion: "2.6.2"}
	sts.Spec.Replicas = ptr.To(int32(1))
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
	require.ErrorIs(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired), portworkload.ErrVoterTemplateRolloutPending)
}

// A withdrawn change can leave the only voter locked. Release it once the
// published template belongs to the current request.
func TestReleaseHeldSingleVoter(t *testing.T) {
	for _, name := range []string{"withdrawn", "registered withdrawal", "image change", "held by the 0.7 controller", "version pending", "active upgrade", "operation lock", "old generation", "another owner", "pending scale"} {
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
			case "version pending":
				c.Spec.Version = "2.7.3"
			case "active upgrade":
				c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{CurrentPartition: 1}
			case "operation lock":
				c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade}
			case "old generation":
				c.Generation++
			case "image change":
				sts.Spec.Template.Spec.Containers[0].Image = "new"
			case "held by the 0.7 controller":
				sts.Annotations[constants.AnnotationVoterRolloutTemplate] = "deferred:template"
			case "another owner":
				pod := &corev1.Pod{}
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: sts.Namespace, Name: sts.Name + "-0"}, pod))
				pod.OwnerReferences[0].UID = otherVoterOwner
				require.NoError(t, m.client.Update(t.Context(), pod))
			case "pending scale":
				c.Spec.Replicas = 3
			}
			require.NoError(t, m.client.Update(t.Context(), sts))
			_, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			want := int32(1)
			if name == "withdrawn" || name == "registered withdrawal" || name == "image change" || name == "held by the 0.7 controller" {
				want = 0
			}
			require.Equal(t, want, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

func TestCorrectionAfterFailedUpgrade(t *testing.T) {
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	for _, tt := range []struct {
		name      string
		partition int32
		want      appsv1.StatefulSetUpdateStrategy
	}{
		{"before the first release", 3, portworkload.PartitionedStrategy(&appsv1.StatefulSet{}, 3)},
		{"after the first release", 2, onDelete},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.CurrentVersion = previousVoterVersion
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion, CurrentPartition: 3,
				Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: "StepDownTimeout"},
			}
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = &tt.partition
			require.NoError(t, m.client.Update(t.Context(), sts))
			desired := sts.DeepCopy()
			desired.Spec.Template.Annotations = map[string]string{"config": "corrected"}
			spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}
			require.NoError(t, m.prepareVoterTemplateRollout(t.Context(), cluster, spec, sts, desired))
			require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, tt.want, sts.Spec.UpdateStrategy)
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

func TestTransitionKeepsExactPublicationSeparate(t *testing.T) {
	_, _, serving, _ := voterTemplateFixture(t)
	desired := serving.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "openbao:proposed"
	transition, err := transitionTarget(serving, desired)
	require.NoError(t, err)
	exact, err := renderedTarget(serving, desired)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		safe bool
		edit func(*corev1.PodTemplateSpec)
	}{
		{"voter resources", true, func(t *corev1.PodTemplateSpec) {
			t.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
		}},
		{"placement", true, func(t *corev1.PodTemplateSpec) { t.Spec.NodeSelector = map[string]string{"zone": "east"} }},
		{"image", false, func(t *corev1.PodTemplateSpec) { t.Spec.Containers[0].Image = "openbao:changed" }},
		{"config", false, func(t *corev1.PodTemplateSpec) { t.Annotations = map[string]string{configHashAnnotation: "new-hash"} }},
		{"helper", false, func(t *corev1.PodTemplateSpec) { t.Spec.InitContainers = []corev1.Container{{Image: "new-helper"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := desired.DeepCopy()
			tc.edit(&edited.Spec.Template)
			key, err := transitionTarget(serving, edited)
			require.NoError(t, err)
			require.Equal(t, tc.safe, key == transition)
			target, err := renderedTarget(serving, edited)
			require.NoError(t, err)
			require.NotEqual(t, exact, target)
		})
	}
}
