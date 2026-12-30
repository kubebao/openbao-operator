package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ClusterOperationsStatus reports accepted operations. A report describes
// progress and outcomes. It does not grant permission to start or retry work.
type ClusterOperationsStatus struct {
	// Upgrade covers rolling and BlueGreen upgrades on this cluster.
	// +optional
	Upgrade *UpgradeReport `json:"upgrade,omitempty"`
}

// UpgradeReport retains at most one active and one finished attempt.
// The operator replaces the report together with the recovery checkpoint.
// +structType=atomic
type UpgradeReport struct {
	// Active identifies the attempt still in progress.
	// +optional
	Active *ActiveUpgrade `json:"active,omitempty"`
	// Last is the most recent attempt with a confirmed outcome. It remains
	// visible when a later attempt starts.
	// +optional
	Last *UpgradeResult `json:"last,omitempty"`
}

// UpgradeExecution identifies one accepted attempt. A retry has a new ID.
type UpgradeExecution struct {
	// ExecutionID is opaque. Compare the full value within the same cluster UID.
	ExecutionID string `json:"executionID"`
	// Strategy is the method chosen for this attempt.
	Strategy UpdateStrategyType `json:"strategy"`
	// FromVersion is the installed version at the start of this attempt.
	FromVersion string `json:"fromVersion"`
	// TargetVersion is the accepted version, even if spec.version changes.
	TargetVersion string `json:"targetVersion"`
	// StartedAt records the start of this attempt when known.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
}

// UpgradeStage describes work in progress. A stage is not a readiness check.
// +kubebuilder:validation:Enum=Preparing;UpdatingVoters;Syncing;AwaitingPromotion;Promoting;Cleanup;RollingBack
type UpgradeStage string

const (
	UpgradeStagePreparing         UpgradeStage = "Preparing"
	UpgradeStageUpdatingVoters    UpgradeStage = "UpdatingVoters"
	UpgradeStageSyncing           UpgradeStage = "Syncing"
	UpgradeStageAwaitingPromotion UpgradeStage = "AwaitingPromotion"
	UpgradeStagePromoting         UpgradeStage = "Promoting"
	UpgradeStageCleanup           UpgradeStage = "Cleanup"
	UpgradeStageRollingBack       UpgradeStage = "RollingBack"
)

// PromotionOffer identifies the validated candidate that an operator can promote.
type PromotionOffer struct {
	// ID is the value to set in spec.upgrade.requests.promote.
	ID string `json:"id"`
	// GreenRevision identifies the candidate that would take over.
	GreenRevision string `json:"greenRevision"`
}

// ActiveUpgrade reports the last step observed by the upgrade controller.
type ActiveUpgrade struct {
	UpgradeExecution `json:",inline"`
	// Stage identifies the work in progress. AwaitingPromotion means the
	// controller completed the synchronization checks and requested approval.
	Stage UpgradeStage `json:"stage"`
	// Promotion is present while this attempt can accept a promotion decision.
	// +optional
	Promotion *PromotionOffer `json:"promotion,omitempty"`
}

// UpgradeOutcome describes how one attempt ended.
// +kubebuilder:validation:Enum=Succeeded;Failed;RolledBack;Cancelled
type UpgradeOutcome string

const (
	UpgradeSucceeded  UpgradeOutcome = "Succeeded"
	UpgradeFailed     UpgradeOutcome = "Failed"
	UpgradeRolledBack UpgradeOutcome = "RolledBack"
	UpgradeCancelled  UpgradeOutcome = "Cancelled"
)

// UpgradeResult records an outcome independently of current cluster health.
type UpgradeResult struct {
	UpgradeExecution `json:",inline"`
	// Outcome applies only to this execution.
	Outcome UpgradeOutcome `json:"outcome"`
	// Reason identifies a reported failure.
	// +optional
	Reason string `json:"reason,omitempty"`
	// FinishedAt records when the controller confirmed this outcome.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}
