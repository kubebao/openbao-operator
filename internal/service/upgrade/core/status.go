package core

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// SetUpgradeStarted initializes the upgrade progress status when an upgrade begins.
func SetUpgradeStarted(status *openbaov1alpha1.OpenBaoClusterStatus, from, to string, replicas int32) {
	now := metav1.Now()

	status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		TargetVersion:    to,
		FromVersion:      from,
		StartedAt:        &now,
		CurrentPartition: replicas, // Start with partition = replicas (no pods updated yet)
		CompletedPods:    []int32{},
		Failure:          nil,
	}
}

// SetUpgradeProgress updates the upgrade progress during the rolling update.
// This is called after each pod is successfully upgraded.
func SetUpgradeProgress(status *openbaov1alpha1.OpenBaoClusterStatus, partition int32, completedPod int32) {
	if status.Upgrade == nil {
		return
	}

	status.Upgrade.CurrentPartition = partition
	status.Upgrade.CompletedPods = append(status.Upgrade.CompletedPods, completedPod)
}

// SetStepDownPerformed records that a leader step-down was performed.
func SetStepDownPerformed(status *openbaov1alpha1.OpenBaoClusterStatus) {
	if status.Upgrade == nil {
		return
	}

	now := metav1.Now()
	status.Upgrade.LastStepDownTime = &now
}

// SetUpgradeFailed marks an upgrade as failed and sets degraded conditions.
// The upgrade progress is preserved to allow resume or manual intervention.
func SetUpgradeFailed(status *openbaov1alpha1.OpenBaoClusterStatus, reason, message string) {
	now := metav1.Now()

	if status.Upgrade == nil {
		status.Upgrade = &openbaov1alpha1.UpgradeProgress{}
	}
	status.Upgrade.Failure = &openbaov1alpha1.ControllerErrorStatus{
		Reason:  reason,
		Message: message,
		At:      &now,
	}
}

// ClearUpgrade clears the upgrade status without marking it complete.
// Used when an upgrade needs to be abandoned (e.g., spec.version changed mid-upgrade).
func ClearUpgrade(status *openbaov1alpha1.OpenBaoClusterStatus) {
	status.Upgrade = nil
}
