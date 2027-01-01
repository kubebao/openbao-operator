package core

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// NewUpgradeProgress starts with every voter awaiting confirmation.
func NewUpgradeProgress(from, to string, replicas int32) *openbaov1alpha1.UpgradeProgress {
	now := metav1.Now()

	return &openbaov1alpha1.UpgradeProgress{
		TargetVersion:    to,
		FromVersion:      from,
		StartedAt:        &now,
		CurrentPartition: replicas,
		CompletedPods:    []int32{},
	}
}

// SetStepDownRequested records the first step-down request for the voter being replaced.
func SetStepDownRequested(status *openbaov1alpha1.OpenBaoClusterStatus) {
	if status.Upgrade == nil || status.Upgrade.LastStepDownTime != nil {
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
