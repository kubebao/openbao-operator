package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// UpgradeOutcome describes how one attempt ended.
// +kubebuilder:validation:Enum=Succeeded;Failed;Cancelled
type UpgradeOutcome string

const (
	UpgradeSucceeded UpgradeOutcome = "Succeeded"
	UpgradeFailed    UpgradeOutcome = "Failed"
	UpgradeCancelled UpgradeOutcome = "Cancelled"
)

// UpgradeResult records how one attempt ended, independently of current
// cluster health. It does not grant permission to start or retry work.
// +structType=atomic
type UpgradeResult struct {
	// ExecutionID identifies the attempt within one cluster UID. A retry has
	// a new ID.
	ExecutionID string `json:"executionID"`
	// FromVersion is the installed version at the start of the attempt.
	FromVersion string `json:"fromVersion"`
	// TargetVersion is the accepted version, even if spec.version changes.
	TargetVersion string `json:"targetVersion"`
	// Outcome applies only to this attempt.
	Outcome UpgradeOutcome `json:"outcome"`
	// Reason identifies a reported failure.
	// +optional
	Reason string `json:"reason,omitempty"`
	// FinishedAt records when the operator confirmed this outcome.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}
