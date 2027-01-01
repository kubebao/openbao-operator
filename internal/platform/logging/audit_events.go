package logging

const (
	// Admission startup events.
	EventAdmissionUnsafeModeEnabled    = "AdmissionUnsafeModeEnabled"
	EventAdmissionDependenciesReady    = "AdmissionDependenciesReady"
	EventAdmissionDependenciesNotReady = "AdmissionDependenciesNotReady"
	EventAdmissionStartupBlocked       = "AdmissionStartupBlocked"
	EventAdmissionCanaryPassed         = "AdmissionCanaryPassed"
	EventAdmissionCanaryFailed         = "AdmissionCanaryFailed"

	// Initialization lifecycle events.
	EventInitStarted   = "Init"
	EventInitFailed    = "InitFailed"
	EventInitCompleted = "InitCompleted"

	// Cross-controller operation lock lifecycle events.
	EventOperationLockAcquired      = "OperationLockAcquired"
	EventOperationLockBlocked       = "OperationLockBlocked"
	EventOperationLockForceAcquired = "OperationLockForceAcquired"
	EventOperationLockReleased      = "OperationLockReleased"

	// Backup lifecycle events.
	EventBackupManualTriggerDetected = "BackupManualTriggerDetected"
	EventBackupJobCreated            = "BackupJobCreated"
	EventBackupJobSucceeded          = "BackupJobSucceeded"
	EventBackupJobFailed             = "BackupJobFailed"

	// Restore lifecycle events.
	EventRestorePhaseTransition = "RestorePhaseTransition"
	EventRestoreJobCreated      = "RestoreJobCreated"
	EventRestoreCompleted       = "RestoreCompleted"
	EventRestoreFailed          = "RestoreFailed"
	EventRestoreLockLost        = "RestoreLockLost"

	// Upgrade lifecycle events.
	EventUpgradeStarted               = "UpgradeStarted"
	EventUpgradeCompleted             = "UpgradeCompleted"
	EventUpgradeFailed                = "UpgradeFailed"
	EventStepDownStarted              = "StepDown"
	EventStepDownCompleted            = "StepDownCompleted"
	EventPreUpgradeSnapshotJobCreated = "PreUpgradeSnapshotJobCreated"
	EventPreUpgradeSnapshotCompleted  = "PreUpgradeSnapshotCompleted"
	EventPreUpgradeSnapshotFailed     = "PreUpgradeSnapshotFailed"

	// Control-plane privilege mutation events.
	EventTenantSecurityViolationBlocked = "TenantSecurityViolationBlocked"
	EventTenantRBACProvisioned          = "TenantRBACProvisioned"
	EventTenantRBACCleaned              = "TenantRBACCleaned"
	EventRetentionSecretOrphaned        = "RetentionSecretOrphaned"
)
