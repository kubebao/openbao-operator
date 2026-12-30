package raftops

import (
	"errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

const testLeaderCandidateB = "candidate-b"

func TestFindLeaderPodByLabel(t *testing.T) {
	t.Parallel()

	readyCondition := []corev1.PodCondition{{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}}

	t.Run("finds exactly one active leader label", func(t *testing.T) {
		t.Parallel()

		pods := []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "vault-0", Labels: map[string]string{portopenbao.LabelActive: "true"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "vault-1", Labels: map[string]string{portopenbao.LabelActive: "false"}}},
		}

		got, ok, err := FindLeaderPodByLabel(pods)
		if err != nil {
			t.Fatalf("FindLeaderPodByLabel() error = %v, want nil", err)
		}
		if !ok || got != "vault-0" {
			t.Fatalf("FindLeaderPodByLabel() = %q, %v, want vault-0, true", got, ok)
		}
	})

	t.Run("ignores deleting and invalid labels", func(t *testing.T) {
		t.Parallel()

		now := metav1.Now()
		pods := []corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "vault-0",
					DeletionTimestamp: &now,
					Labels:            map[string]string{portopenbao.LabelActive: "true"},
				},
			},
			{ObjectMeta: metav1.ObjectMeta{Name: "vault-1", Labels: map[string]string{portopenbao.LabelActive: "not-a-bool"}}},
		}

		got, ok, err := FindLeaderPodByLabel(pods)
		if err != nil {
			t.Fatalf("FindLeaderPodByLabel() error = %v, want nil", err)
		}
		if ok || got != "" {
			t.Fatalf("FindLeaderPodByLabel() = %q, %v, want empty, false", got, ok)
		}
	})

	t.Run("errors when multiple active labels are present", func(t *testing.T) {
		t.Parallel()

		pods := []corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Name: "vault-0", Labels: map[string]string{portopenbao.LabelActive: "true"}}, Status: corev1.PodStatus{Conditions: readyCondition}},
			{ObjectMeta: metav1.ObjectMeta{Name: "vault-1", Labels: map[string]string{portopenbao.LabelActive: "true"}}, Status: corev1.PodStatus{Conditions: readyCondition}},
		}

		_, _, err := FindLeaderPodByLabel(pods)
		if err == nil {
			t.Fatal("FindLeaderPodByLabel() error = nil, want multiple leader error")
		}
	})
}

func TestFindClusterLeaderPodSelection(t *testing.T) {
	t.Parallel()
	cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "vault", Namespace: "ns"}}
	ready := corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	now := metav1.Now()
	const first = "candidate-a"
	for _, tc := range []struct {
		name, source, leader string
		active               []string
		firstErr             error
		probed               []string
	}{
		{name: "one active label needs no probes", source: "label", leader: first, active: []string{first}},
		{name: "only eligible pods up to the first leader", source: "api", leader: testLeaderCandidateB, probed: []string{first, testLeaderCandidateB}},
		{name: "ambiguous labels and a failed probe", source: "api", leader: testLeaderCandidateB, active: []string{first, testLeaderCandidateB},
			firstErr: errors.New("temporary failure"), probed: []string{first, testLeaderCandidateB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pods := []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "deleting", DeletionTimestamp: &now}, Status: ready},
				{ObjectMeta: metav1.ObjectMeta{Name: "not-ready"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pending"}, Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: ready.Conditions}},
				{ObjectMeta: metav1.ObjectMeta{Name: "sealed", Labels: map[string]string{portopenbao.LabelSealed: "true"}}, Status: ready},
				{ObjectMeta: metav1.ObjectMeta{Name: first}, Status: ready},
				{ObjectMeta: metav1.ObjectMeta{Name: testLeaderCandidateB, Labels: map[string]string{portopenbao.LabelSealed: "unknown"}}, Status: ready},
				{ObjectMeta: metav1.ObjectMeta{Name: "later"}, Status: ready},
			}
			for i := range pods {
				if slices.Contains(tc.active, pods[i].Name) {
					pods[i].Labels = map[string]string{portopenbao.LabelActive: "true"}
				}
			}
			var probed []string
			factory := func(config portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
				if config.BaseURL == ClusterPodURL(cluster, first) {
					probed = append(probed, first)
					return stubClusterActions{leaderErr: tc.firstErr}, nil
				}
				require.Equal(t, ClusterPodURL(cluster, testLeaderCandidateB), config.BaseURL)
				probed = append(probed, testLeaderCandidateB)
				return stubClusterActions{isLeader: true}, nil
			}
			got, source, ok := FindClusterLeaderPod(t.Context(), logr.Discard(), nil, factory, cluster, pods, ClusterPodClientOptions{})
			require.True(t, ok)
			require.Equal(t, tc.source, source)
			require.Equal(t, tc.leader, got)
			require.Equal(t, tc.probed, probed)
		})
	}
}
