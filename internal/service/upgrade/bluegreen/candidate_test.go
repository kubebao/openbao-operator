package bluegreen

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func candidateFixture(t *testing.T) (*api.OpenBaoCluster, *appsv1.StatefulSet, []corev1.Pod) {
	t.Helper()
	c := promotionCluster()
	bg := c.Status.BlueGreen
	set := executionTestStatefulSet(c, bg.GreenRevision, bg.GreenReplicas, bg.GreenImage)
	set.UID = bg.Commitment.GreenUID
	set.Status = appsv1.StatefulSetStatus{CurrentRevision: bg.Commitment.GreenControllerRevision,
		UpdateRevision: bg.Commitment.GreenControllerRevision, Replicas: bg.GreenReplicas, ReadyReplicas: bg.GreenReplicas, CurrentReplicas: bg.GreenReplicas}
	pods := make([]corev1.Pod, bg.GreenReplicas)
	for i := range pods {
		pod := newRevisionPod(c, bg.GreenRevision, fmt.Sprintf("%s-%d", set.Name, i))
		pod.UID = types.UID("uid-" + pod.Name)
		pod.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(c, bg.GreenRevision)
		pod.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.UpdateRevision
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pod.Spec.Containers = set.Spec.Template.Spec.Containers
		markPodReadyUnsealed(pod)
		pods[i] = *pod
	}
	return c, set, pods
}

func TestPromotionNeedsIntactCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*appsv1.StatefulSet, []corev1.Pod)
	}{
		{"recreated pool", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.UID = "replacement-workload" }},
		{"foreign owner", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.OwnerReferences[0].UID = "foreign-cluster" }},
		{"changed controller revision", func(s *appsv1.StatefulSet, _ []corev1.Pod) { s.Status.UpdateRevision = "later" }},
		{"repeated ordinal", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Name = p[0].Name }},
		{"repeated identity", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].UID = p[0].UID }},
		{"foreign pod", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].OwnerReferences[0].UID = "foreign-statefulset" }},
		{"mixed template", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Labels[appsv1.StatefulSetRevisionLabel] = "old" }},
		{"sealed", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Labels[portopenbao.LabelSealed] = "true" }},
		{"not ready", func(_ *appsv1.StatefulSet, p []corev1.Pod) { p[1].Status.Conditions = nil }},
		{"terminating", func(_ *appsv1.StatefulSet, p []corev1.Pod) { now := metav1.Now(); p[1].DeletionTimestamp = &now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s, p := candidateFixture(t)
			tc.change(s, p)
			binding, _ := candidateBinding(c, s, p)
			require.Empty(t, binding)
		})
	}
}

func TestPromotionRechecksBeforeRestartedEffect(t *testing.T) {
	c, s, pods := candidateFixture(t)
	bg := c.Status.BlueGreen
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	blue.UID = bg.Commitment.BlueUID
	binding, err := candidateBinding(c, s, pods)
	require.NoError(t, err)
	require.NotEmpty(t, binding)
	bg.Commitment.SyncBinding = binding
	scheme := newBlueGreenTestScheme(t)
	objects := candidateObjects(pods, blue, s)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	m := &Manager{client: cli, reader: cli, scheme: scheme}
	_, err = m.decideSyncPromotion(logr.Discard(), c, binding)
	require.NoError(t, err)
	publishOffer(c)
	c.Spec.Upgrade.Requests.Promote = bg.Commitment.Promotion.ID
	got, err := m.decideSyncPromotion(logr.Discard(), c, binding)
	require.NoError(t, err)
	require.Equal(t, api.PhasePromoting, got.nextPhase)
	bg.Phase = got.nextPhase
	c = c.DeepCopy()
	c.Spec.Upgrade.Requests = nil
	require.NoError(t, m.verifyPromotion(t.Context(), c))
	s.UID = "new-pool"
	require.NoError(t, cli.Delete(t.Context(), s))
	s.ResourceVersion = ""
	require.NoError(t, cli.Create(t.Context(), s))
	require.Error(t, m.verifyPromotion(t.Context(), c))
}

func TestDeploymentCapturesFirstGreenIdentity(t *testing.T) {
	c, s, pods := candidateFixture(t)
	bg := c.Status.BlueGreen
	bg.Phase = api.PhaseDeployingGreen
	bg.Commitment.GreenControllerRevision = ""
	bg.Commitment.GreenUID = ""
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	blue.UID = bg.Commitment.BlueUID
	pod := newRevisionPod(c, bg.BlueRevision, blue.Name+"-0")
	markPodReadyUnsealed(pod)
	objects := candidateObjects(pods, c, s, blue, pod)
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(objects...).Build()
	workload := &workloadRuntimeStub{greenTemplateErr: fmt.Errorf("mounted configuration or init image changed")}
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: workload}
	target, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.ErrorContains(t, err, "changed before admission")
	require.Nil(t, workload.checkedGreen)
	require.Empty(t, bg.Commitment.GreenUID)
	bg.Commitment.TargetHash = target.hash
	c.Spec.Replicas = bg.GreenReplicas + 2
	// A managed same-name replacement can have the correct revision, count
	// and main image but a different init image or mounted configuration.
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.ErrorIs(t, err, workload.greenTemplateErr)
	require.Empty(t, bg.Commitment.GreenUID)
	require.Empty(t, bg.Commitment.GreenControllerRevision)
	require.NotNil(t, workload.checkedGreen)
	require.Equal(t, s.UID, workload.checkedGreen.UID)
	require.Equal(t, target.config, workload.lastConfigContent)
	require.Equal(t, target.image, workload.lastVerifiedImage)
	require.Equal(t, target.init, workload.lastVerifiedInitImage)
	require.Equal(t, bg.GreenReplicas, workload.lastCluster.Spec.Replicas)
	require.Equal(t, bg.GreenReplicas+2, c.Spec.Replicas)
	workload.greenTemplateErr = nil
	outcome, err := m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, api.PhaseJoiningMesh, outcome.nextPhase)
	require.Equal(t, s.UID, bg.Commitment.GreenUID)
	require.Equal(t, s.Status.CurrentRevision, bg.Commitment.GreenControllerRevision)
	bg.Commitment.GreenUID = "different-candidate"
	_, err = m.handlePhaseDeployingGreen(t.Context(), logr.Discard(), c)
	require.Error(t, err)
}

func candidateObjects(pods []corev1.Pod, resources ...client.Object) []client.Object {
	objects := make([]client.Object, len(resources), len(resources)+len(pods))
	copy(objects, resources)
	for i := range pods {
		objects = append(objects, &pods[i])
	}
	return objects
}
