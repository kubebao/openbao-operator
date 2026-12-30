package raftops

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// FindLeaderPodByLabel returns the single pod marked as leader via labels.
// Deleting pods are ignored. Invalid label values are skipped. If multiple
// leader labels are observed, an error is returned so callers can avoid acting
// on ambiguous state.
func FindLeaderPodByLabel(pods []corev1.Pod) (string, bool, error) {
	var leader string
	count := 0
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		active, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelActive)
		if err == nil && present && active {
			leader = pod.Name
			count++
		}
	}
	if count > 1 {
		return "", false, fmt.Errorf("multiple leaders detected via pod labels (%d)", count)
	}
	return leader, count == 1, nil
}

// API probes require a running, ready Pod. Only an explicit seal blocks a probe.
func eligibleLeaderProbePod(pod *corev1.Pod) bool {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			sealed, present, err := portopenbao.ParseBoolLabel(pod.Labels, portopenbao.LabelSealed)
			return err != nil || !present || !sealed
		}
	}
	return false
}
