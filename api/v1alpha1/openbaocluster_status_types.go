/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RollingUpgradeInputs records the image and pool sizes accepted for a rolling
// upgrade. Each pool keeps its concrete Pod template on the owned StatefulSet.
type RollingUpgradeInputs struct {
	// SnapshotUID identifies the completed pre-upgrade Job, even after cleanup.
	// +optional
	SnapshotUID string `json:"snapshotUID,omitempty"`
	// SnapshotPolicy identifies the backup inputs accepted with the recovery point.
	// +optional
	SnapshotPolicy string `json:"snapshotPolicy,omitempty"`
	// Image is the submitted image reference before digest resolution.
	Image string `json:"image"`
	// Replicas counts the voters that must finish this upgrade. A pending
	// reduction can make this count higher than spec.replicas.
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas"`
	// ReadReplicas is the number of readers that must converge before a voter can change.
	// +kubebuilder:validation:Minimum=0
	ReadReplicas int32 `json:"readReplicas"`
	// TransitionHash identifies the authorized workload inputs across voter placement edits.
	// +optional
	TransitionHash string `json:"transitionHash,omitempty"`
	// ResolvedImage is the server image selected by the image policy.
	// +optional
	ResolvedImage string `json:"resolvedImage,omitempty"`
	// ResolvedInitImage is the configuration renderer selected by the image policy.
	// +optional
	ResolvedInitImage string `json:"resolvedInitImage,omitempty"`
	// ReadinessSeconds bounds the reader and voter rollout from startedAt.
	// +optional
	ReadinessSeconds int64 `json:"readinessSeconds,omitempty"`
	// VoterUID identifies the serving voter StatefulSet.
	// +optional
	VoterUID string `json:"voterUID,omitempty"`
	// VoterSource identifies the voter template before this transition.
	// +optional
	VoterSource string `json:"voterSource,omitempty"`
	// VoterTarget verifies the proposed or published voter template.
	// +optional
	VoterTarget string `json:"voterTarget,omitempty"`
	// VoterCorrection permits a retry to replace a published target with mixed voter revisions.
	// +optional
	VoterCorrection bool `json:"voterCorrection,omitempty"`
	// VoterFence invalidates conditional writes for an earlier proposal.
	// +optional
	VoterFence string `json:"voterFence,omitempty"`
	// ReaderUID identifies the serving reader StatefulSet.
	// +optional
	ReaderUID string `json:"readerUID,omitempty"`
	// ReaderSource identifies the reader template before this transition.
	// +optional
	ReaderSource string `json:"readerSource,omitempty"`
	// ReaderTarget verifies the proposed or published reader template.
	// +optional
	ReaderTarget string `json:"readerTarget,omitempty"`
}

// UpgradeProgress tracks the state of an in-progress upgrade.
type UpgradeProgress struct {
	// ExecutionID identifies the current rolling upgrade attempt.
	// It remains stable across controller restarts and changes when a retry is accepted.
	// Older in-flight upgrades can omit it until an explicit retry is accepted.
	// +optional
	ExecutionID string `json:"executionID,omitempty"`
	// Inputs preserves the accepted request while a later edit waits in spec.
	// Older attempts can omit it.
	// +optional
	Inputs *RollingUpgradeInputs `json:"inputs,omitempty"`
	// PreUpgradeSnapshotJobName identifies the successful snapshot Job for this
	// rolling upgrade. The controller can resume after Kubernetes removes the Job.
	// +optional
	PreUpgradeSnapshotJobName string `json:"preUpgradeSnapshotJobName,omitempty"`
	// TargetVersion is the version being upgraded to.
	TargetVersion string `json:"targetVersion"`
	// FromVersion is the version being upgraded from.
	FromVersion string `json:"fromVersion"`
	// StartedAt is when the upgrade began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// CompletedAt records when the target workload passed the final rollout checks.
	// Lifecycle records this timestamp and the accepted version together before it releases the lock.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// CurrentPartition counts voters not yet observed Ready on the accepted revision.
	// Older controllers reported the StatefulSet partition here.
	CurrentPartition int32 `json:"currentPartition"`
	// CompletedPods lists ordinals of pods that have been successfully upgraded.
	// +optional
	CompletedPods []int32 `json:"completedPods,omitempty"`
	// LastStepDownTime records when the controller first asked the voter being
	// replaced to step down as leader. The operator clears it when that voter
	// is upgraded.
	// +optional
	LastStepDownTime *metav1.Time `json:"lastStepDownTime,omitempty"`
	// Failure is the structured rolling-upgrade failure status.
	// The upgrade has failed if Failure.Reason contains a non-whitespace character.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	Failure *ControllerErrorStatus `json:"failure,omitempty"`
}

// FailureReason returns the rolling failure reason without surrounding whitespace.
func (p *UpgradeProgress) FailureReason() string {
	if p == nil || p.Failure == nil {
		return ""
	}
	return strings.TrimSpace(p.Failure.Reason)
}

// Failed reports whether the attempt has a nonblank failure reason.
func (p *UpgradeProgress) Failed() bool {
	return p.FailureReason() != ""
}

// ControllerErrorStatus describes an error that Health can report in cluster conditions.
type ControllerErrorStatus struct {
	// Reason is a low-cardinality identifier for the error.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is a human-readable error message (best-effort).
	// +optional
	Message string `json:"message,omitempty"`
	// At is when the error was observed (best-effort).
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// WorkloadControllerStatus records workload reconciliation progress.
type WorkloadControllerStatus struct {
	// PolicyRevision identifies the last complete built-in policy bundle verified
	// or repaired successfully. This records reconciliation progress, not authorization.
	// +optional
	PolicyRevision string `json:"policyRevision,omitempty"`

	// PolicyReconciliation records individual policy observations and retry scheduling.
	// +optional
	PolicyReconciliation *PolicyReconciliationStatus `json:"policyReconciliation,omitempty"`

	// LastError records a workload reconciliation error.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	LastError *ControllerErrorStatus `json:"lastError,omitempty"`
}

// PolicyReconciliationStatus records progress without granting OpenBao permissions.
type PolicyReconciliationStatus struct {
	// Revisions contains the last verified content digest for each observed policy.
	// An empty digest means the policy was observed missing or different and awaits repair.
	// An absent entry means the policy has not been observed; it does not block operations.
	// Failed reads retain the last observation; OpenBao still authorizes every operation.
	// +optional
	Revisions map[string]string `json:"revisions,omitempty"`
	// AttemptedRevision identifies the bundle used for the last attempt.
	// A desired bundle change bypasses the previous retry delay.
	// +optional
	AttemptedRevision string `json:"attemptedRevision,omitempty"`
	// LastVerified is when the complete desired bundle was last verified or repaired.
	// Unchanged successful observations are refreshed at most once every five minutes.
	// +optional
	LastVerified *metav1.Time `json:"lastVerified,omitempty"`
	// RetryAfter delays policy requests after a failure, including during unrelated reconciles.
	// +optional
	RetryAfter *metav1.Time `json:"retryAfter,omitempty"`
	// LastError reports policy failures independently of infrastructure and Autopilot errors.
	// +optional
	LastError *ControllerErrorStatus `json:"lastError,omitempty"`
}

// AdminOpsControllerStatus records errors from the operation phase of Lifecycle.
type AdminOpsControllerStatus struct {
	// LastError records a backup or upgrade reconciliation error.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	LastError *ControllerErrorStatus `json:"lastError,omitempty"`
}

// BlueGreenPhase is a high-level summary of blue/green upgrade state.
// +kubebuilder:validation:Enum=Idle;DeployingGreen;JoiningMesh;Syncing;Promoting;DemotingBlue;Cleanup;RestoringReadReplicas;RollingBack;RollbackCleanup
type BlueGreenPhase string

const (
	// PhaseIdle indicates no blue/green upgrade is in progress.
	PhaseIdle BlueGreenPhase = "Idle"
	// PhaseDeployingGreen indicates the Green StatefulSet is being created and pods are becoming ready.
	// This phase includes waiting for pods to be unsealed.
	PhaseDeployingGreen BlueGreenPhase = "DeployingGreen"
	// PhaseJoiningMesh indicates Green pods are joining the Raft cluster as non-voters.
	PhaseJoiningMesh BlueGreenPhase = "JoiningMesh"
	// PhaseSyncing indicates waiting for Green nodes to catch up with Blue nodes.
	PhaseSyncing BlueGreenPhase = "Syncing"
	// PhasePromoting indicates Green nodes are being promoted to voters.
	PhasePromoting BlueGreenPhase = "Promoting"
	// PhaseDemotingBlue indicates Blue nodes are being demoted to non-voters.
	PhaseDemotingBlue BlueGreenPhase = "DemotingBlue"
	// PhaseCleanup indicates Blue StatefulSet is being deleted.
	PhaseCleanup BlueGreenPhase = "Cleanup"
	// PhaseRestoringReadReplicas indicates the steady-state read-replica pool is
	// being restored after cutover cleanup and must converge before the upgrade
	// returns to Idle.
	PhaseRestoringReadReplicas BlueGreenPhase = "RestoringReadReplicas"
	// PhaseRollingBack indicates the upgrade is being rolled back.
	// Blue nodes are re-promoted and Green nodes are demoted.
	PhaseRollingBack BlueGreenPhase = "RollingBack"
	// PhaseRollbackCleanup indicates Green StatefulSet is being deleted after rollback.
	PhaseRollbackCleanup BlueGreenPhase = "RollbackCleanup"
)

// BlueGreenValidationHookStage identifies the durable execution boundary
// reached by a pre-promotion validation hook.
// +kubebuilder:validation:Enum=Prepared;Committed;Created;TerminalObserved;Unknown
type BlueGreenValidationHookStage string

const (
	// BlueGreenValidationHookStagePrepared indicates that the expected Job
	// identity is durable, but Job creation has not been committed.
	BlueGreenValidationHookStagePrepared BlueGreenValidationHookStage = "Prepared"
	// BlueGreenValidationHookStageCommitted indicates that the controller
	// durably committed to one Job creation attempt. A missing Job after this
	// point is ambiguous and is not recreated automatically.
	BlueGreenValidationHookStageCommitted BlueGreenValidationHookStage = "Committed"
	// BlueGreenValidationHookStageCreated indicates that the controller
	// persisted the created Job identity.
	BlueGreenValidationHookStageCreated BlueGreenValidationHookStage = "Created"
	// BlueGreenValidationHookStageTerminalObserved indicates that the controller
	// persisted the terminal Job result.
	BlueGreenValidationHookStageTerminalObserved BlueGreenValidationHookStage = "TerminalObserved"
	// BlueGreenValidationHookStageUnknown indicates that the controller cannot
	// prove whether the committed validation hook ran.
	BlueGreenValidationHookStageUnknown BlueGreenValidationHookStage = "Unknown"
)

// BlueGreenValidationHookResult is the persisted terminal result of a
// pre-promotion validation hook Job.
// +kubebuilder:validation:Enum=Succeeded;Failed
type BlueGreenValidationHookResult string

const (
	// BlueGreenValidationHookResultSucceeded indicates that the validation hook
	// Job succeeded.
	BlueGreenValidationHookResultSucceeded BlueGreenValidationHookResult = "Succeeded"
	// BlueGreenValidationHookResultFailed indicates that the validation hook Job
	// failed.
	BlueGreenValidationHookResultFailed BlueGreenValidationHookResult = "Failed"
)

// BlueGreenValidationHookStatus records the expected identity and durable
// receipts for one pre-promotion validation hook execution.
type BlueGreenValidationHookStatus struct {
	// OperationID identifies the blue/green upgrade attempt that owns this hook.
	OperationID string `json:"operationID"`
	// GreenRevision identifies the Green revision validated by this hook.
	GreenRevision string `json:"greenRevision"`
	// SpecHash identifies the normalized validation hook specification.
	SpecHash string `json:"specHash"`
	// Stage is the latest durable execution boundary observed by the controller.
	Stage BlueGreenValidationHookStage `json:"stage"`
	// JobName is the expected validation hook Job name.
	JobName string `json:"jobName"`
	// JobUID is the UID returned for the created validation hook Job.
	// +optional
	JobUID types.UID `json:"jobUID,omitempty"`
	// PreparedAt is when the expected hook identity became durable.
	// +optional
	PreparedAt *metav1.Time `json:"preparedAt,omitempty"`
	// CommittedAt is when the controller committed to one Job creation attempt.
	// +optional
	CommittedAt *metav1.Time `json:"committedAt,omitempty"`
	// CreatedAt is when the controller persisted the created Job receipt.
	// +optional
	CreatedAt *metav1.Time `json:"createdAt,omitempty"`
	// TerminalResult is the persisted terminal Job result.
	// +optional
	TerminalResult BlueGreenValidationHookResult `json:"terminalResult,omitempty"`
	// TerminalObservedAt is when the controller persisted the terminal Job result.
	// +optional
	TerminalObservedAt *metav1.Time `json:"terminalObservedAt,omitempty"`
}

// BlueGreenStatus preserves the last handoff from an earlier operator.
// A completed switch can retain an idle record that identifies the serving voters.
type BlueGreenStatus struct {
	// Phase is the current phase of the blue/green upgrade.
	Phase BlueGreenPhase `json:"phase,omitempty"`
	// OperationID identifies the current blue/green upgrade attempt.
	// +optional
	OperationID string `json:"operationID,omitempty"`
	// BlueRevision is the hash/name of the currently active cluster.
	BlueRevision string `json:"blueRevision,omitempty"`
	// BlueControllerRevision is the Kubernetes StatefulSet controller revision
	// of Blue. It identifies an unrevisioned rolling workload after switching to
	// BlueGreen without requiring the existing Pods to be restarted or relabeled.
	// +optional
	BlueControllerRevision string `json:"blueControllerRevision,omitempty"`
	// BlueImage is the container image used by the Blue cluster.
	// This ensures the Blue cluster is not actively upgraded when spec.image changes.
	BlueImage string `json:"blueImage,omitempty"`
	// BlueReplicas is the voter population captured when the upgrade starts.
	// It remains fixed until Green becomes the stable workload.
	// +optional
	// +kubebuilder:validation:Minimum=1
	BlueReplicas int32 `json:"blueReplicas,omitempty"`
	// GreenImage records the Green target image or the verified tag for a
	// version spelling change. In Idle, Status accepts the new spelling
	// only if spec.image and spec.version still match GreenImage and
	// GreenVersion.
	// +optional
	GreenImage string `json:"greenImage,omitempty"`
	// GreenVersion records the Green target version or a verified change
	// to the spelling of the running version. After promotion, it remains
	// set in Idle until status.currentVersion records the promoted version.
	// In Idle with GreenImage set, Lifecycle clears both fields after it
	// accepts the spelling or the request changes.
	// +optional
	GreenVersion string `json:"greenVersion,omitempty"`
	// GreenReplicas is the replica count selected for the in-flight target.
	// +optional
	// +kubebuilder:validation:Minimum=1
	GreenReplicas int32 `json:"greenReplicas,omitempty"`
	// GreenRevision is the hash/name of the next cluster (if upgrade in progress).
	GreenRevision string `json:"greenRevision,omitempty"`
	// ManualPromotionRequired records whether the operator needs approval
	// to promote Green. After the operator requires approval, enabling
	// automatic promotion cannot remove this requirement for the attempt.
	// +optional
	ManualPromotionRequired bool `json:"manualPromotionRequired,omitempty"`
	// StartTime is when the current phase began.
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// JobFailureCount tracks consecutive job failures in the current phase.
	// Reset to 0 on phase transition or successful job completion.
	// +optional
	JobFailureCount int32 `json:"jobFailureCount,omitempty"`
	// LastJobFailure records the name of the last failed job for debugging.
	// +optional
	LastJobFailure string `json:"lastJobFailure,omitempty"`
	// PreUpgradeSnapshotJobName is the name of the backup job triggered at upgrade start.
	// +optional
	PreUpgradeSnapshotJobName string `json:"preUpgradeSnapshotJobName,omitempty"`
	// ValidationHook records the expected identity and durable execution receipts
	// for the current pre-promotion validation hook.
	// +optional
	ValidationHook *BlueGreenValidationHookStatus `json:"validationHook,omitempty"`
	// RollbackReason records why a rollback was triggered (if any).
	// +optional
	RollbackReason string `json:"rollbackReason,omitempty"`
	// RollbackStartTime is when the rollback was initiated.
	// +optional
	RollbackStartTime *metav1.Time `json:"rollbackStartTime,omitempty"`
	// RollbackAttempt increments each time rollback automation is retried.
	// It is used to produce stable, deterministic Job names per attempt.
	// +optional
	RollbackAttempt int32 `json:"rollbackAttempt,omitempty"`
}

// UpgradeRequestStatus tracks which explicit upgrade request values have already been handled.
type UpgradeRequestStatus struct {
	// LastHandledRetry is the last observed spec.upgrade.requests.retry value
	// that the operator has handled.
	// +optional
	LastHandledRetry string `json:"lastHandledRetry,omitempty"`
	// LastHandledPromote is the last observed spec.upgrade.requests.promote
	// value that the operator has handled.
	// +optional
	LastHandledPromote string `json:"lastHandledPromote,omitempty"`
	// LastHandledRollback is the last observed spec.upgrade.requests.rollback
	// value that the operator has handled.
	// +optional
	LastHandledRollback string `json:"lastHandledRollback,omitempty"`
}

// BackupStatus tracks the state of backups for a cluster.
type BackupStatus struct {
	// Retention stores the active cleanup workload and its last independent outcome.
	// +optional
	Retention *BackupRetentionStatus `json:"retention,omitempty"`

	// SuccessfulBackups counts newly observed successful backup Jobs.
	// +optional
	SuccessfulBackups int64 `json:"successfulBackups,omitempty"`
	// LatestSnapshot contains the latest executor's source observation.
	// +optional
	LatestSnapshot *BackupSnapshotSummary `json:"latestSnapshot,omitempty"`
	// RestoreTest stores one active run and one last result.
	// +optional
	RestoreTest *RestoreTestStatus `json:"restoreTest,omitempty"`

	// LastBackupTime is the timestamp of the last successful backup.
	// +optional
	LastBackupTime *metav1.Time `json:"lastBackupTime,omitempty"`
	// LastAttemptTime is the timestamp of the last backup attempt, regardless of outcome.
	// This is used to avoid retry loops when a scheduled backup fails.
	// +optional
	LastAttemptTime *metav1.Time `json:"lastAttemptTime,omitempty"`
	// LastAttemptScheduledTime is the scheduled time of the last backup attempt.
	// It is derived from the cron schedule and used to ensure at-most-once execution
	// per scheduled window.
	// +optional
	LastAttemptScheduledTime *metav1.Time `json:"lastAttemptScheduledTime,omitempty"`
	// LastHandledManualTrigger is the last observed manual trigger token that
	// has progressed into an actual backup attempt.
	// +optional
	LastHandledManualTrigger string `json:"lastHandledManualTrigger,omitempty"`
	// LastBackupSize is the size in bytes of the last successful backup.
	// +optional
	LastBackupSize int64 `json:"lastBackupSize,omitempty"`
	// LastBackupDuration is how long the last backup took (e.g., "45s").
	// +optional
	LastBackupDuration string `json:"lastBackupDuration,omitempty"`
	// LastBackupName is the object key/path of the last successful backup.
	// +optional
	LastBackupName string `json:"lastBackupName,omitempty"`
	// NextScheduledBackup is when the next backup is scheduled.
	// +optional
	NextScheduledBackup *metav1.Time `json:"nextScheduledBackup,omitempty"`
	// ConsecutiveFailures is the number of consecutive backup failures.
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`
	// LastFailureReason is the low-cardinality reason code for the last backup failure (if applicable).
	// +optional
	LastFailureReason string `json:"lastFailureReason,omitempty"`
	// LastFailureMessage is the detailed message for the last backup failure (if applicable).
	// +optional
	LastFailureMessage string `json:"lastFailureMessage,omitempty"`
	// LastFailureTime is when the last backup failure was recorded.
	// +optional
	LastFailureTime *metav1.Time `json:"lastFailureTime,omitempty"`
	// LastFailedJobUID identifies the latest failed backup Job counted in
	// consecutiveFailures. A successful backup clears it.
	// +optional
	LastFailedJobUID types.UID `json:"lastFailedJobUID,omitempty"`
	// LastFailedJobCreationTime orders failed Jobs after Kubernetes deletes the last counted Job.
	// +optional
	LastFailedJobCreationTime *metav1.Time `json:"lastFailedJobCreationTime,omitempty"`
	// LastFailedJobName breaks ties between failed Jobs created in the same second.
	// +optional
	LastFailedJobName string `json:"lastFailedJobName,omitempty"`
}

// ReadReplicaStorageStatus captures observed storage state for the read-replica
// pool.
type ReadReplicaStorageStatus struct {
	// DesiredPVCs is the number of data PVCs expected for the read-replica pool.
	// +optional
	DesiredPVCs int32 `json:"desiredPVCs,omitempty"`
	// BoundPVCs is the number of observed data PVCs for the read-replica pool.
	// +optional
	BoundPVCs int32 `json:"boundPVCs,omitempty"`
	// StorageClassName is the effective StorageClass observed for the
	// read-replica PVCs when it is consistent.
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// ReadReplicaStatus reports the requested reader ordinals. An omitted
// count means the operator could not determine it or readers are disabled.
// A count of zero means the operator observed no matching readers.
type ReadReplicaStatus struct {
	// DesiredReplicas reflects spec.readReplicas.replicas.
	// +optional
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`
	// ReadyReplicas counts Ready reader Pods in the current StatefulSet.
	// +optional
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`
	// RegisteredReplicas counts readers registered as non-voters in Raft.
	// +optional
	RegisteredReplicas *int32 `json:"registeredReplicas,omitempty"`
	// HealthyReplicas counts non-voting readers that Raft Autopilot reports as healthy.
	// +optional
	HealthyReplicas *int32 `json:"healthyReplicas,omitempty"`
	// Storage describes the data claims for read replicas.
	// +optional
	Storage ReadReplicaStorageStatus `json:"storage,omitempty"`
}

// ClusterRestoreStatus retains restart observations from earlier operator releases.
// New restores report status, including managed restarts, on OpenBaoRestore.
type ClusterRestoreStatus struct {
	// Name identifies the OpenBaoRestore recorded by an earlier release.
	// +optional
	Name string `json:"name,omitempty"`
	// UID identifies the OpenBaoRestore recorded by an earlier release.
	// +optional
	UID string `json:"uid,omitempty"`
	// RestartCompletedAt is the legacy timestamp for a controller-observed voter
	// restart. Administrator-led recovery does not update this field.
	// +optional
	RestartCompletedAt *metav1.Time `json:"restartCompletedAt,omitempty"`
}

// VoterStatus reports the active voter pool. A missing count means Health
// could not establish it. Zero means Health observed no matching replicas.
type VoterStatus struct {
	// PublishedReplicas is the size of the active voter pool published to Kubernetes.
	// During a resize, this can differ from both spec.replicas and the upgrade target.
	// A missing value means the operator could not confirm the publication.
	// +kubebuilder:validation:Minimum=1
	// +optional
	PublishedReplicas *int32 `json:"publishedReplicas,omitempty"`
	// ReadyReplicas counts Ready replicas reported by the active StatefulSet.
	// +optional
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`
	// UpdatedReplicas counts Pods on the published template, regardless of readiness.
	// +optional
	UpdatedReplicas *int32 `json:"updatedReplicas,omitempty"`
}

// OpenBaoStatus reports initialization and service registration observations
// for the active voter pool. Missing fields mean the observation is unavailable.
type OpenBaoStatus struct {
	// Initialized is true once the operator confirms initialization. Before
	// confirmation, false requires all active voters to report uninitialized.
	// +optional
	Initialized *bool `json:"initialized,omitempty"`
	// ReportedLeader names the only voter reporting active leadership. This
	// observation does not establish Raft quorum.
	// +optional
	ReportedLeader string `json:"reportedLeader,omitempty"`
	// Version is the unambiguous version reported by every active voter.
	// +optional
	Version string `json:"version,omitempty"`
	// SealedReplicas counts sealed voters when every active voter reports seal state.
	// +optional
	SealedReplicas *int32 `json:"sealedReplicas,omitempty"`
}

// OpenBaoClusterStatus defines the observed state of an OpenBaoCluster.
type OpenBaoClusterStatus struct {
	// ObservedGeneration is the most recent metadata.generation that has been
	// reconciled into this status.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Phase is a high-level summary of the cluster state.
	// +optional
	Phase ClusterPhase `json:"phase,omitempty"`
	// ActiveLeader is the current Raft leader pod name, for example "prod-cluster-0".
	// +optional
	ActiveLeader string `json:"activeLeader,omitempty"`
	// ReadyReplicas is the number of replicas that are currently Ready.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// Voters reports the active voter pool separately from read replicas.
	// +optional
	Voters *VoterStatus `json:"voters,omitempty"`
	// OpenBao reports observations from the active voter pool.
	// +optional
	OpenBao *OpenBaoStatus `json:"openbao,omitempty"`
	// ReadReplicas captures observed state for the read-replica pool.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	ReadReplicas *ReadReplicaStatus `json:"readReplicas,omitempty"`
	// CurrentVersion is the version that Lifecycle established at installation
	// or confirmed after the last completed upgrade. Individual voters can run
	// different versions during an upgrade.
	// +optional
	CurrentVersion string `json:"currentVersion,omitempty"`
	// AcceptedUpgradeStrategy is the upgrade strategy the operator has accepted
	// after applying idle-state transition guards. While a requested strategy
	// change is blocked, controllers continue using this strategy so an existing
	// operation can finish safely.
	// +optional
	AcceptedUpgradeStrategy UpdateStrategyType `json:"acceptedUpgradeStrategy,omitempty"`
	// Initialized indicates whether the OpenBao cluster has been initialized.
	// This is set to true after the first pod is initialized using bao operator init
	// or after self-initialization completes.
	// +optional
	Initialized bool `json:"initialized,omitempty"`
	// SelfInitialized indicates whether the cluster was initialized using
	// OpenBao's self-initialization feature. When true, no root token Secret
	// exists for this cluster (the root token was auto-revoked).
	// +optional
	SelfInitialized bool `json:"selfInitialized,omitempty"`
	// LastUpgrade is the most recent attempt with a confirmed outcome. It
	// remains visible when a later attempt starts.
	// +optional
	LastUpgrade *UpgradeResult `json:"lastUpgrade,omitempty"`
	// Upgrade is the rolling recovery checkpoint. For progress, read the
	// Upgrading condition. The checkpoint can remain after an attempt
	// finishes or fails.
	// +optional
	// +kubebuilder:validation:Nullable
	Upgrade *UpgradeProgress `json:"upgrade,omitempty"`
	// UpgradeRequests tracks which explicit upgrade request values have already
	// been handled so one-shot requests are edge-triggered instead of level-triggered.
	// +optional
	// +kubebuilder:validation:Nullable
	UpgradeRequests *UpgradeRequestStatus `json:"upgradeRequests,omitempty"`
	// Backup tracks the state of backups for this cluster.
	// +optional
	// +kubebuilder:validation:Nullable
	Backup *BackupStatus `json:"backup,omitempty"`
	// Restore retains post-restore restart status written by earlier releases.
	// It is deprecated: new restores report status on OpenBaoRestore, and the
	// operator reads this field only to preserve legacy Pod templates.
	// +optional
	// +kubebuilder:validation:Nullable
	Restore *ClusterRestoreStatus `json:"restore,omitempty"`
	// BlueGreen preserves the previous operator’s voter identity. A switch to
	// RollingUpdate must finish on a compatible operator before an upgrade.
	// +optional
	// +kubebuilder:validation:Nullable
	BlueGreen *BlueGreenStatus `json:"blueGreen,omitempty"`
	// ControllerState holds recovery checkpoints for the operator. Clients
	// use conditions and operation results to monitor the cluster.
	// +optional
	ControllerState *ClusterControllerState `json:"controllerState,omitempty"`
	// OperationLock prevents concurrent long-running operations (upgrade/backup/restore)
	// from acting on the same cluster at the same time.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	OperationLock *OperationLockStatus `json:"operationLock,omitempty"`
	// RestoreCancellationUID identifies the last restore request that needed a
	// separate status write to invalidate a pending lock acquisition. It does
	// not indicate lock ownership or completion of cancellation.
	// +optional
	RestoreCancellationUID types.UID `json:"restoreCancellationUID,omitempty"`
	// BreakGlass records when the operator has halted quorum-risk automation and requires
	// explicit operator acknowledgment to continue.
	// +optional
	// +kubebuilder:validation:Nullable
	BreakGlass *BreakGlassStatus `json:"breakGlass,omitempty"`
	// Workload records infrastructure reconciliation progress.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	Workload *WorkloadControllerStatus `json:"workload,omitempty"`
	// AdminOps reports errors from the backup and upgrade workflows.
	// +optional
	// +nullable
	// +kubebuilder:validation:Nullable
	AdminOps *AdminOpsControllerStatus `json:"adminOps,omitempty"`
	// Conditions represent the current state of the OpenBaoCluster resource.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ClusterOperation identifies a mutually-exclusive operator operation.
// +kubebuilder:validation:Enum=Upgrade;Backup;Restore
type ClusterOperation string

const (
	ClusterOperationUpgrade ClusterOperation = "Upgrade"
	ClusterOperationBackup  ClusterOperation = "Backup"
	ClusterOperationRestore ClusterOperation = "Restore"
)

// OperationLockStatus represents a status-based lock held by the operator.
// +structType=atomic
type OperationLockStatus struct {
	// Operation is the operation currently holding the lock.
	// +optional
	Operation ClusterOperation `json:"operation,omitempty"`
	// Holder is a stable identifier for the lock holder (controller/component).
	// +optional
	Holder string `json:"holder,omitempty"`
	// RequestUID identifies the resource that owns this operation. Reusing
	// a request name does not transfer ownership to the new object.
	// +optional
	RequestUID types.UID `json:"requestUID,omitempty"`
	// Message provides human-readable context for why the lock is held.
	// +optional
	Message string `json:"message,omitempty"`
	// AcquiredAt is when the lock was first acquired.
	// +optional
	AcquiredAt *metav1.Time `json:"acquiredAt,omitempty"`
	// RenewedAt is updated when the holder reasserts the lock during reconciliation.
	// +optional
	RenewedAt *metav1.Time `json:"renewedAt,omitempty"`
}

// BreakGlassReason describes why the operator required manual intervention.
// +kubebuilder:validation:Enum=RollbackConsensusRepairFailed;RollbackCleanupPeerRemovalFailed
type BreakGlassReason string

const (
	BreakGlassReasonRollbackConsensusRepairFailed    BreakGlassReason = "RollbackConsensusRepairFailed"
	BreakGlassReasonRollbackCleanupPeerRemovalFailed BreakGlassReason = "RollbackCleanupPeerRemovalFailed"
)

// BreakGlassStatus captures safe-mode / break-glass state and recovery guidance.
type BreakGlassStatus struct {
	// Active indicates whether break glass mode is currently active.
	// +optional
	Active bool `json:"active,omitempty"`
	// Reason is a stable, typed reason for entering break glass mode.
	// +optional
	Reason BreakGlassReason `json:"reason,omitempty"`
	// Message provides a short summary of the detected unsafe state.
	// +optional
	Message string `json:"message,omitempty"`
	// Nonce is the acknowledgment token required to resume automation.
	// +optional
	Nonce string `json:"nonce,omitempty"`
	// EnteredAt is when break glass mode became active.
	// +optional
	EnteredAt *metav1.Time `json:"enteredAt,omitempty"`
	// Steps provides deterministic recovery guidance.
	// +optional
	Steps []string `json:"steps,omitempty"`
	// AcknowledgedAt records when break glass was acknowledged.
	// +optional
	AcknowledgedAt *metav1.Time `json:"acknowledgedAt,omitempty"`
}
