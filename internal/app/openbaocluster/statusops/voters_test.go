package statusops

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	previousVoterVersion = "2.7.2"
	activeVoterVersion   = "2.7.3"
)

func activePool() (*api.OpenBaoCluster, *StatusState) {
	c := newOpenBaoClusterStatusTestObject()
	c.Name, c.Generation, c.UID = "vaults", 5, "active"
	c.Spec.Replicas, c.Spec.Version, c.Spec.Image = 3, activeVoterVersion, "openbao:2.7.3"
	c.Status.Initialized = true
	c.Status.CurrentVersion = previousVoterVersion
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace, Generation: 19, UID: "set",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID),
				constants.AnnotationClusterGeneration: "5", constants.AnnotationVoterTemplateVersion: c.Spec.Version,
				constants.AnnotationVoterTemplateSource: c.Spec.Image, constants.AnnotationResolvedMainImage: c.Spec.Image}},
		Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 19, Replicas: 3, ReadyReplicas: 3, UpdateRevision: "rev"},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: c.Spec.Image}}
	sts.Status.UpdatedReplicas = 3
	st := &StatusState{}
	st.StatefulSet, st.PublishedReplicas = sts, *sts.Spec.Replicas
	st.ReadyReplicas = &sts.Status.ReadyReplicas
	for i := range 3 {
		st.Pods = append(st.Pods, corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", sts.Name, i), Namespace: sts.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				Labels: map[string]string{portopenbao.LabelActive: fmt.Sprint(i == 0), portopenbao.LabelVersion: activeVoterVersion,
					portopenbao.LabelInitialized: "true", portopenbao.LabelSealed: "false", appsv1.StatefulSetRevisionLabel: "rev"}},
			Spec: *sts.Spec.Template.Spec.DeepCopy(),
		})
		pod := &st.Pods[i]
		pod.UID = types.UID(pod.Name)
		maps.Copy(pod.Labels, resourceidentity.VoterPodSelectorLabels(c))
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	observeVoterLabels(st)
	return c, st
}

func observePool(t *testing.T, c *api.OpenBaoCluster, fixture *StatusState) *StatusState {
	t.Helper()
	builder := fake.NewClientBuilder()
	if fixture.StatefulSet != nil {
		builder.WithObjects(fixture.StatefulSet)
	}
	for i := range fixture.Pods {
		builder.WithObjects(&fixture.Pods[i])
	}
	state, err := (Dependencies{Reader: builder.Build()}).GatherState(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: metav1.Now()})
	return state
}

func TestVoterReadinessUsesPublishedCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		request, ready         int32
		availability, adoption metav1.ConditionStatus
	}{
		{"before reduction", 1, 3, metav1.ConditionTrue, metav1.ConditionUnknown},
		{"only requested count ready", 1, 1, metav1.ConditionFalse, metav1.ConditionUnknown},
		{"before expansion", 5, 3, metav1.ConditionTrue, metav1.ConditionUnknown},
		{"updated but unavailable", 3, 0, metav1.ConditionFalse, metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fixture := activePool()
			c.Spec.Replicas = tc.request
			fixture.StatefulSet.Status.ReadyReplicas = tc.ready
			for i := tc.ready; i < 3; i++ {
				fixture.Pods[i].Status.Conditions[0].Status = corev1.ConditionFalse
			}
			state := observePool(t, c, fixture)
			require.Equal(t, ptr.To(int32(3)), state.UpdatedReplicas())
			available := findCondition(t, c, api.ConditionAvailable)
			require.Equal(t, tc.availability, available.Status)
			require.Equal(t, tc.availability == metav1.ConditionTrue, c.Status.Phase == api.ClusterPhaseRunning)
			require.Equal(t, tc.adoption, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
			require.Equal(t, ptr.To(int32(3)), c.Status.Voters.PublishedReplicas)
			require.Equal(t, &tc.ready, c.Status.Voters.ReadyReplicas)
			require.Equal(t, tc.ready, c.Status.ReadyReplicas)
			require.Equal(t, activeVoterVersion, c.Status.OpenBao.Version)
			if tc.ready == 1 {
				require.Contains(t, available.Message, "1/3")
			}
		})
	}
}

func TestPublicVoterObservations(t *testing.T) {
	t.Parallel()
	c, st := activePool()
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	now := metav1.Now()
	apply := func() {
		ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: st, Now: now})
	}
	apply()
	require.Equal(t, &api.VoterStatus{
		PublishedReplicas: ptr.To(int32(3)), ReadyReplicas: ptr.To(int32(3)), UpdatedReplicas: ptr.To(int32(3)),
	}, c.Status.Voters)
	require.Equal(t, &api.OpenBaoStatus{Initialized: ptr.To(true), Version: activeVoterVersion, ReportedLeader: st.LeaderName, SealedReplicas: ptr.To(int32(0))}, c.Status.OpenBao)
	require.Equal(t, previousVoterVersion, c.Status.CurrentVersion)
	require.Equal(t, int32(3), c.Status.ReadyReplicas)
	check := func(kind api.ConditionType, status metav1.ConditionStatus) {
		t.Helper()
		cond := meta.FindStatusCondition(c.Status.Conditions, string(kind))
		require.NotNil(t, cond)
		require.Equal(t, c.Generation, cond.ObservedGeneration)
		require.Equal(t, status, cond.Status)
	}
	check(api.ConditionVoterTemplateCurrent, metav1.ConditionTrue)
	check(api.ConditionReadReplicasRegistered, metav1.ConditionUnknown)
	st.ReadReplicaMembershipKnown = true
	st.Pods[0].Labels[portopenbao.LabelVersion] = previousVoterVersion
	st.Pods[0].Labels[portopenbao.LabelSealed] = "true"
	st.Pods[0].Labels[appsv1.StatefulSetRevisionLabel] = "old"
	st.Pods[1].Spec.Containers[0].Image = "stale"
	apply()
	require.Empty(t, c.Status.OpenBao.Version)
	require.Equal(t, ptr.To(int32(1)), c.Status.OpenBao.SealedReplicas)
	require.Equal(t, ptr.To(int32(1)), c.Status.Voters.UpdatedReplicas)
	check(api.ConditionVoterTemplateCurrent, metav1.ConditionFalse)
	check(api.ConditionReadReplicasRegistered, metav1.ConditionFalse)
	st.ReadReplicaRegisteredReplicas = 1
	st.Pods[2].Labels[appsv1.StatefulSetRevisionLabel] = "old"
	st.StatefulSet.Status.ReadyReplicas = 0
	for i := range st.Pods {
		st.Pods[i].Status.Conditions[0].Status = corev1.ConditionFalse
	}
	apply()
	require.Equal(t, ptr.To(int32(0)), c.Status.Voters.UpdatedReplicas)
	require.Equal(t, ptr.To(int32(0)), c.Status.Voters.ReadyReplicas)
	check(api.ConditionReadReplicasRegistered, metav1.ConditionTrue)
	c.Spec.ReadReplicas = nil
	c.Generation++
	apply()
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	check(api.ConditionVoterTemplateCurrent, metav1.ConditionUnknown)
	require.Nil(t, meta.FindStatusCondition(c.Status.Conditions, string(api.ConditionReadReplicasRegistered)))
	check(api.ConditionRaftMembershipReady, metav1.ConditionTrue)
	ApplyPausedPolicy(BlockedPolicyInput{Cluster: c, Now: now})
	require.Nil(t, c.Status.OpenBao)
	require.Nil(t, c.Status.Voters)
	check(api.ConditionVoterTemplateCurrent, metav1.ConditionUnknown)
}

func TestSameVersionDoesNotProveTemplateAdoption(t *testing.T) {
	t.Parallel()
	c, fixture := activePool()
	c.Status.CurrentVersion = c.Spec.Version
	fixture.Pods[0].Labels[appsv1.StatefulSetRevisionLabel] = "prior-template"
	fixture.Pods[1].Spec.Containers[0].Image = "prior-image"
	observePool(t, c, fixture)
	require.Equal(t, activeVoterVersion, c.Status.OpenBao.Version)
	require.Equal(t, ptr.To(int32(1)), c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
	require.Equal(t, metav1.ConditionFalse, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
}

func TestPromotedVotersAwaitOrdinaryPublication(t *testing.T) {
	t.Parallel()
	c, s := activePool()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	c.Status.CurrentVersion = c.Spec.Version
	c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "green"})
	sts := s.StatefulSet
	sts.Name = c.Name + "-green"
	sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	sts.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: "green"}
	delete(sts.Annotations, constants.AnnotationVoterTemplateSource)
	for i := range s.Pods {
		p := &s.Pods[i]
		p.Name = fmt.Sprintf("%s-%d", sts.Name, i)
		p.OwnerReferences[0].Name = sts.Name
		p.Labels[constants.LabelOpenBaoRevision] = "green"
	}
	observePool(t, c, s)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
	require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	// An identical template can become current without replacing any Pods.
	sts.Annotations[constants.AnnotationVoterTemplateSource] = c.Spec.Image
	observePool(t, c, s)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
}

func TestVoterFactsHaveIndependentEvidence(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*StatusState){
		"status ahead of Pod": func(s *StatusState) { s.Pods[0].Status.Conditions[0].Status = corev1.ConditionFalse },
		"status behind Pods":  func(s *StatusState) { s.StatefulSet.Status.ReadyReplicas-- },
		"missing condition":   func(s *StatusState) { s.Pods[2].Status.Conditions = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c, fixture := activePool()
			change(fixture)
			observePool(t, c, fixture)
			require.Nil(t, c.Status.Voters.ReadyReplicas)
			require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionAvailable).Status)
			require.Equal(t, ptr.To(int32(3)), c.Status.Voters.UpdatedReplicas)
			require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
		})
	}
	for name, change := range map[string]func(*StatusState){
		"prior version marker": func(s *StatusState) {
			s.StatefulSet.Annotations[constants.AnnotationVoterTemplateVersion] = previousVoterVersion
		},
		"stale resolved image": func(s *StatusState) {
			s.StatefulSet.Annotations[constants.AnnotationResolvedMainImage] = "openbao:2.7.2"
		},
		"missing image":    func(s *StatusState) { s.Pods[0].Spec.Containers[0].Image = "" },
		"unknown revision": func(s *StatusState) { s.StatefulSet.Status.UpdateRevision = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c, fixture := activePool()
			change(fixture)
			observePool(t, c, fixture)
			require.Equal(t, ptr.To(int32(3)), c.Status.Voters.ReadyReplicas)
			require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
			require.Nil(t, c.Status.Voters.UpdatedReplicas)
			require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
		})
	}
}

func TestReaderFirstRestartHoldsVoterAdoption(t *testing.T) {
	t.Parallel()
	c, f := activePool()
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	c.Spec.Runtime = &api.RuntimeConfig{RestartAt: "2026-04-19T12:00:00Z"}
	sts := f.StatefulSet
	sts.Spec.Template.Annotations = map[string]string{constants.AnnotationRestartAt: "2026-04-18T12:00:00Z"}
	// Workload acknowledges the generation before the readers finish restarting.
	observePool(t, c, f)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)

	sts.Spec.Template.Annotations[constants.AnnotationRestartAt] = c.Spec.Runtime.RestartAt
	sts.Status.UpdateRevision = "restarted"
	sts.Status.UpdatedReplicas = 0
	observePool(t, c, f)
	require.Equal(t, ptr.To(int32(0)), c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionFalse, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)

	for i := range f.Pods {
		f.Pods[i].Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
		f.Pods[i].Annotations = maps.Clone(sts.Spec.Template.Annotations)
	}
	sts.Status.UpdatedReplicas = 3
	observePool(t, c, f)
	require.Equal(t, ptr.To(int32(3)), c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
}

func TestRevisionChangeAfterHandoffCountsReplacements(t *testing.T) {
	t.Parallel()
	c, f := activePool()
	c.Status.CurrentVersion = c.Spec.Version
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
	c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
	c.Status.SetServingVoters(&api.VoterPoolIdentity{ControllerRevision: "prior-promotion"})
	sts := f.StatefulSet
	sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	sts.Status.CurrentRevision, sts.Status.UpdatedReplicas = c.Status.ServingVoters().ControllerRevision, 1
	for i := 1; i < len(f.Pods); i++ {
		f.Pods[i].Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	}
	observePool(t, c, f)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
	require.Equal(t, ptr.To(int32(3)), c.Status.Voters.ReadyReplicas)
	require.Equal(t, ptr.To(int32(1)), c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionFalse, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)

	for i := range f.Pods {
		f.Pods[i].Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	}
	sts.Status.CurrentRevision, sts.Status.UpdatedReplicas = sts.Status.UpdateRevision, 3
	observePool(t, c, f)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
}

func TestReadyVoterRefreshDuringReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                        string
		rolling                     *api.UpgradeProgress
		mixed, missingSource, short bool
	}{
		{name: "stable voters"},
		{name: "ordinary template rollout", mixed: true, short: true},
		{name: "rolling upgrade before adoption is known", rolling: &api.UpgradeProgress{TargetVersion: activeVoterVersion}, missingSource: true, short: true},
		{name: "failed rolling upgrade", rolling: &api.UpgradeProgress{Failure: &api.ControllerErrorStatus{Reason: "Timeout"}}, mixed: true},
		{name: "historical image without its source", missingSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := activePool()
			c.Status.Upgrade = tc.rolling
			if tc.mixed {
				f.Pods[0].Labels[appsv1.StatefulSetRevisionLabel] = "earlier"
				f.StatefulSet.Status.UpdatedReplicas--
			}
			if tc.missingSource {
				delete(f.StatefulSet.Annotations, constants.AnnotationVoterTemplateSource)
			}
			state := observePool(t, c, f)
			require.True(t, state.Available())
			// A second pass starts from an unchanged Ready count.
			result := ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: metav1.Now()})
			if tc.short {
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			} else {
				require.Zero(t, result.RequeueAfter)
			}
		})
	}
}

func TestReadyVoterRefreshBeforePublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stamp string
		elapsed     time.Duration
		want        time.Duration
	}{
		{name: "publication has not started", stamp: "4", want: constants.RequeueShort},
		{name: "a write conflict delayed publication", stamp: "4", elapsed: constants.RequeueStandard / 2, want: constants.RequeueShort},
		{name: "older generation remains blocked", stamp: "4", elapsed: constants.RequeueStandard},
		{name: "no published generation", stamp: ""},
		{name: "future generation", stamp: "6"},
		{name: "invalid generation", stamp: "broken"},
		{name: "transition timestamp in the future", stamp: "4", elapsed: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := activePool()
			c.Status.CurrentVersion = c.Spec.Version
			f.StatefulSet.Annotations[constants.AnnotationClusterGeneration] = tc.stamp
			state := observePool(t, c, f)
			require.True(t, state.Available())
			condition := findCondition(t, c, api.ConditionVoterTemplateCurrent)
			require.Equal(t, metav1.ConditionUnknown, condition.Status)
			// Status updates from other controllers must not extend the fast checks.
			now := metav1.NewTime(condition.LastTransitionTime.Add(tc.elapsed))
			got := ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: now})
			require.Equal(t, tc.want, got.RequeueAfter)
		})
	}
}

func TestHealthReportsPreparationBeforeVoterChanges(t *testing.T) {
	t.Parallel()
	for _, stage := range []api.UpgradeStage{api.UpgradeStagePreparing, api.UpgradeStageTakingSnapshot} {
		t.Run(string(stage), func(t *testing.T) {
			c, f := activePool()
			execution := api.UpgradeExecution{
				ExecutionID: "accepted", Strategy: api.UpdateStrategyRollingUpdate,
				FromVersion: previousVoterVersion, TargetVersion: activeVoterVersion,
			}
			report := &api.UpgradeReport{Active: &api.ActiveUpgrade{UpgradeExecution: execution, Stage: stage}}
			c.Status.Operations = &api.ClusterOperationsStatus{Upgrade: report}
			c.Spec.Version = "2.8.0"
			state := observePool(t, c, f)
			require.True(t, state.Available())
			cond := findCondition(t, c, api.ConditionUpgrading)
			require.Equal(t, metav1.ConditionTrue, cond.Status)
			require.Contains(t, cond.Message, activeVoterVersion)
			require.NotContains(t, cond.Message, c.Spec.Version)
			require.Equal(t, api.ClusterPhaseUpgrading, c.Status.Phase)
			refresh := func() time.Duration {
				result := ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: metav1.Now()})
				return result.RequeueAfter
			}
			require.Equal(t, constants.RequeueShort, refresh())
			// A terminal result is history. The caller can reuse the same Pod observation.
			report.Active = nil
			report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: api.UpgradeCancelled}
			refresh()
			require.Equal(t, metav1.ConditionFalse, findCondition(t, c, api.ConditionUpgrading).Status)
			require.Equal(t, api.ClusterPhaseRunning, c.Status.Phase)
			require.True(t, state.Available())
		})
	}
}

func TestReadyVoterRefreshForEditQueuedDuringUpgrade(t *testing.T) {
	t.Parallel()
	c, f := activePool()
	c.Status.Upgrade = &api.UpgradeProgress{TargetVersion: c.Spec.Version}
	f.StatefulSet.Annotations[constants.AnnotationClusterGeneration] = "4"
	state := observePool(t, c, f)
	require.True(t, state.Available())
	require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionUpgrading).Status)
	pending := findCondition(t, c, api.ConditionVoterTemplateCurrent)
	require.Equal(t, metav1.ConditionUnknown, pending.Status)

	// A new request can wait longer than a normal interval for the upgrade to finish.
	finished := pending.LastTransitionTime.Add(2 * constants.RequeueStandard)
	c.Status.Upgrade = nil
	c.Status.CurrentVersion = c.Spec.Version
	for _, tc := range []struct {
		elapsed, want time.Duration
	}{
		{0, constants.RequeueShort},
		{constants.RequeueStandard / 2, constants.RequeueShort},
		{constants.RequeueStandard, 0},
	} {
		now := metav1.NewTime(finished.Add(tc.elapsed))
		got := ApplyPolicy(logr.Discard(), PolicyInput{Cluster: c, Original: c.DeepCopy(), State: state, Now: now})
		require.Equal(t, tc.want, got.RequeueAfter, "time since the upgrade finished: %s", tc.elapsed)
		require.Equal(t, pending, findCondition(t, c, api.ConditionVoterTemplateCurrent))
	}
}

func TestRetainedVotersAfterPromotion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		partition int32
		reason    string
	}{
		{"promoted voters retained", 3, "VoterTemplateRetained"},
		{"rollout resumed", 2, "RolloutInProgress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := activePool()
			c.Status.CurrentVersion = c.Spec.Version

			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "promoted"})
			sts := f.StatefulSet
			sts.Name = resourceidentity.VoterStatefulSetName(c, "promoted")
			sts.Spec.Template.Labels = resourceidentity.VoterPodSelectorLabelsWithRevision(c, "promoted")
			sts.Status.CurrentRevision, sts.Status.UpdatedReplicas = "join", 0
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(tc.partition)},
			}
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = portworkload.DeferredVoterTemplatePrefix + strings.Repeat("a", 64)
			sts.Status.CurrentReplicas = sts.Status.Replicas
			for i := range f.Pods {
				p := &f.Pods[i]
				p.Name = fmt.Sprintf("%s-%d", sts.Name, i)
				p.OwnerReferences[0].Name = sts.Name
				maps.Copy(p.Labels, sts.Spec.Template.Labels)
				p.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
			}
			state := observePool(t, c, f)
			require.Equal(t, ptr.To(int32(3)), c.Status.Voters.ReadyReplicas)
			require.Equal(t, ptr.To(int32(0)), c.Status.Voters.UpdatedReplicas)
			require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
			cond := findCondition(t, c, api.ConditionVoterTemplateCurrent)
			require.Equal(t, metav1.ConditionFalse, cond.Status)
			require.Equal(t, tc.reason, cond.Reason)
			if tc.reason == ReasonVoterTemplateRetained {
				require.Zero(t, determineStatusRequeue(logr.Discard(), PolicyInput{State: state, Original: c, Cluster: c, Now: metav1.Now()}).RequeueAfter)
			}
		})
	}
}

func TestUnverifiedPoolCannotProveAvailabilityOrAdoption(t *testing.T) {
	t.Parallel()
	c, f := activePool()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Status.BlueGreen = &api.BlueGreenStatus{BlueControllerRevision: "rev", GreenRevision: "candidate", GreenReplicas: 3, Phase: api.PhaseSyncing}
	state := observePool(t, c, f)
	require.False(t, state.Available())
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
}

func TestPartialPoolCannotReportWholePool(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*StatusState){
		"missing publication count": func(s *StatusState) { s.StatefulSet.Spec.Replicas = nil },
		"empty publication":         func(s *StatusState) { s.StatefulSet.Spec.Replicas = ptr.To(int32(0)) },
		"terminal voter":            func(s *StatusState) { s.Pods[1].Status.Phase = corev1.PodFailed },
		"completed voter":           func(s *StatusState) { s.Pods[1].Status.Phase = corev1.PodSucceeded },
		"stale generation":          func(s *StatusState) { s.StatefulSet.Status.ObservedGeneration-- },
		"foreign set":               func(s *StatusState) { s.StatefulSet.OwnerReferences[0].UID = "other" },
		"other pool":                func(s *StatusState) { s.StatefulSet.Name += "-retired" },
		"foreign voter":             func(s *StatusState) { s.Pods[1].OwnerReferences[0].UID = "former-owner" },
		"duplicate voter UID":       func(s *StatusState) { s.Pods[1].UID = s.Pods[0].UID },
		"missing voter UID":         func(s *StatusState) { s.Pods[1].UID = "" },
		"reader": func(s *StatusState) {
			s.Pods[1].Labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
		},
		"missing voter": func(s *StatusState) { s.Pods = s.Pods[:2] },
		"terminating voter": func(s *StatusState) {
			s.Pods[2].DeletionTimestamp = ptr.To(metav1.Now())
			s.Pods[2].Finalizers = []string{"hold"}
		},
		"scaling":     func(s *StatusState) { s.StatefulSet.Status.Replicas++ },
		"missing set": func(s *StatusState) { s.StatefulSet = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c, s := activePool()
			observePool(t, c, s)
			require.NotEmpty(t, c.Status.OpenBao.Version)
			require.Equal(t, metav1.ConditionTrue, findCondition(t, c, api.ConditionAvailable).Status)
			change(s)
			observePool(t, c, s)
			require.Equal(t, &api.OpenBaoStatus{Initialized: ptr.To(true)}, c.Status.OpenBao)
			require.Empty(t, c.Status.ActiveLeader)
			require.Zero(t, c.Status.ReadyReplicas)
			require.Nil(t, c.Status.Voters.ReadyReplicas)
			require.Nil(t, c.Status.Voters.UpdatedReplicas)
			require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionAvailable).Status)
			require.Equal(t, metav1.ConditionUnknown, findCondition(t, c, api.ConditionVoterTemplateCurrent).Status)
		})
	}
}

func TestIncompleteRegistrationsDoNotInferFacts(t *testing.T) {
	t.Parallel()
	c, s := activePool()
	c.Status.Initialized = false
	for i := range s.Pods {
		s.Pods[i].Labels[portopenbao.LabelVersion] = "2.7.3-build"
		s.Pods[i].Labels[portopenbao.LabelInitialized] = "false"
	}
	s.Pods[1].Labels[portopenbao.LabelSealed] = "invalid"
	s.Pods[1].Labels[portopenbao.LabelActive] = "true"
	delete(s.Pods[2].Labels, appsv1.StatefulSetRevisionLabel)
	observeActiveVoters(c, s)
	require.Equal(t, &api.OpenBaoStatus{Initialized: ptr.To(false)}, c.Status.OpenBao)
	require.Nil(t, c.Status.Voters.UpdatedReplicas)
	delete(s.Pods[1].Labels, portopenbao.LabelActive)
	delete(s.Pods[1].Labels, portopenbao.LabelInitialized)
	observeActiveVoters(c, s)
	require.Equal(t, &api.OpenBaoStatus{}, c.Status.OpenBao)
}
