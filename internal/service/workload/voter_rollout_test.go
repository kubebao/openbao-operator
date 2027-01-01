package workload

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

func TestApprovedTargetRequiresUnfailedAttempt(t *testing.T) {
	_, c, sts, _ := voterTemplateFixture(t)
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	source, err := portworkload.RollingTarget(sts)
	require.NoError(t, err)
	c.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
	c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "attempt", FromVersion: c.Status.CurrentVersion,
		Inputs: &openbaov1alpha1.RollingUpgradeInputs{
			TransitionHash: "accepted", VoterUID: string(sts.UID), VoterSource: source, VoterTarget: "next", Replicas: *sts.Spec.Replicas,
		},
		Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: " \t"},
	}
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, RollingTarget: "next", Replicas: *sts.Spec.Replicas}
	require.True(t, spec.approvedTarget(c, sts))
	c.Status.Upgrade.Failure.Reason = "PodNotReady"
	require.False(t, spec.approvedTarget(c, sts))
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
