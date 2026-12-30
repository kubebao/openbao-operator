package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ClusterOperationsStatus reports accepted operations. A report describes
// progress and outcomes. It does not grant permission to start or retry work.
type ClusterOperationsStatus struct {
	// Upgrade reports rolling upgrades on this cluster.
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

// ActiveUpgrade returns the current report, or nil when only history remains.
func (s *OpenBaoClusterStatus) ActiveUpgrade() *ActiveUpgrade {
	if s.Operations == nil || s.Operations.Upgrade == nil {
		return nil
	}
	return s.Operations.Upgrade.Active
}

// UpgradeExecution identifies one accepted attempt. A retry has a new ID.
type UpgradeExecution struct {
	// ExecutionID identifies this attempt from preparation to completion.
	// Compare the entire value within one cluster UID. The value can differ
	// from the controller's recovery checkpoint.
	ExecutionID string `json:"executionID"`
	// Strategy is the method chosen for this attempt.
	Strategy UpdateStrategyType `json:"strategy"`
	// FromVersion is the installed version at the start of this attempt.
	FromVersion string `json:"fromVersion"`
	// TargetVersion is the accepted version, even if spec.version changes.
	TargetVersion string `json:"targetVersion"`
	// VoterReplicas is the number of voters committed to this rollout.
	// Preparation and older attempts can lack a confirmed count.
	// +kubebuilder:validation:Minimum=1
	// +optional
	VoterReplicas int32 `json:"voterReplicas,omitempty"`
	// StartedAt records the start of the rollout when known. Preparation
	// can start before this time.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
}

// UpgradeStage describes work in progress. A stage is not a readiness check.
// +kubebuilder:validation:Enum=Preparing;TakingSnapshot;UpdatingVoters
type UpgradeStage string

const (
	// UpgradeStagePreparing means the operator has accepted the target and is
	// checking the prerequisites for publishing it.
	UpgradeStagePreparing UpgradeStage = "Preparing"
	// UpgradeStageTakingSnapshot means the operator has reserved a snapshot
	// and is waiting for it to complete. The Job might not exist yet.
	UpgradeStageTakingSnapshot UpgradeStage = "TakingSnapshot"
	// UpgradeStageUpdatingVoters covers the rollout and the final checks
	// that confirm the target version.
	UpgradeStageUpdatingVoters UpgradeStage = "UpdatingVoters"
)

// ActiveUpgrade reports the last step observed by the upgrade controller.
type ActiveUpgrade struct {
	UpgradeExecution `json:",inline"`
	// Stage identifies the work in progress.
	Stage UpgradeStage `json:"stage"`
}

// UpgradeOutcome describes how one attempt ended.
// +kubebuilder:validation:Enum=Succeeded;Failed;Cancelled
type UpgradeOutcome string

const (
	UpgradeSucceeded UpgradeOutcome = "Succeeded"
	UpgradeFailed    UpgradeOutcome = "Failed"
	UpgradeCancelled UpgradeOutcome = "Cancelled"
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
