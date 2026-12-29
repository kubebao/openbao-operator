package statusops

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func activePool() (*api.OpenBaoCluster, *StatusState) {
	c := newOpenBaoClusterStatusTestObject()
	c.Name, c.Generation, c.UID = "vaults", 5, "active"
	c.Spec.Replicas, c.Spec.Version = 3, "2.7.4"
	c.Status.Initialized = true
	c.Status.CurrentVersion = "2.7.2"
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace, Generation: 19, UID: "set",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID), constants.AnnotationClusterGeneration: "5"}},
		Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3))},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 19, Replicas: 3, ReadyReplicas: 3, UpdateRevision: "rev"},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "openbao:2.7.3"}}
	st := &StatusState{StatefulSet: sts, ReadyReplicas: 3, LeaderName: c.Name + "-0", LeaderCount: 1}
	for i := range 3 {
		st.Pods = append(st.Pods, corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", sts.Name, i), Namespace: sts.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				Labels: map[string]string{portopenbao.LabelActive: fmt.Sprint(i == 0), portopenbao.LabelVersion: "2.7.3",
					portopenbao.LabelInitialized: "true", portopenbao.LabelSealed: "false", appsv1.StatefulSetRevisionLabel: "rev"}},
			Spec: *sts.Spec.Template.Spec.DeepCopy(),
		})
	}
	return c, st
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
	require.Equal(t, &api.VoterStatus{ReadyReplicas: ptr.To(int32(3)), UpdatedReplicas: ptr.To(int32(3))}, c.Status.Voters)
	require.Equal(t, &api.OpenBaoStatus{Initialized: ptr.To(true), Version: "2.7.3", ReportedLeader: st.LeaderName, SealedReplicas: ptr.To(int32(0))}, c.Status.OpenBao)
	require.Equal(t, "2.7.2", c.Status.CurrentVersion)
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
	st.Pods[0].Labels[portopenbao.LabelVersion] = "2.7.2"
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
	st.StatefulSet.Status.ReadyReplicas, st.ReadyReplicas = 0, 0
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

func TestPartialPoolCannotReportWholePool(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*StatusState){
		"stale generation":  func(s *StatusState) { s.StatefulSet.Status.ObservedGeneration-- },
		"foreign set":       func(s *StatusState) { s.StatefulSet.OwnerReferences[0].UID = "other" },
		"other pool":        func(s *StatusState) { s.StatefulSet.Name += "-retired" },
		"foreign voter":     func(s *StatusState) { s.Pods[1].OwnerReferences[0].UID = "former-owner" },
		"duplicate voter":   func(s *StatusState) { s.Pods[1].Name = s.Pods[0].Name },
		"missing voter":     func(s *StatusState) { s.Pods = s.Pods[:2] },
		"terminating voter": func(s *StatusState) { s.Pods[2].DeletionTimestamp = ptr.To(metav1.Now()) },
		"scaling":           func(s *StatusState) { s.StatefulSet.Status.Replicas++ },
		"missing set":       func(s *StatusState) { s.StatefulSet = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c, s := activePool()
			observeActiveVoters(c, s)
			require.NotEmpty(t, c.Status.OpenBao.Version)
			change(s)
			observeActiveVoters(c, s)
			require.Equal(t, &api.OpenBaoStatus{Initialized: ptr.To(true)}, c.Status.OpenBao)
			require.Nil(t, c.Status.Voters.UpdatedReplicas)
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
