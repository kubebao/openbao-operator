package raftops

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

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
