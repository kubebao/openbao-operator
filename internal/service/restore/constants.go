package restore

import "github.com/kubebao/openbao-operator/internal/platform/constants"

// Reason constants for OpenBaoRestore conditions.
const (
	// ReasonRestoreValidationStarted indicates restore validation has started.
	ReasonRestoreValidationStarted = "RestoreValidationStarted"

	// RestoreConfigurationConditionType reports whether operator-known restore
	// prerequisites such as auth references, storage credential references, and
	// hardened-profile egress requirements are satisfied.
	RestoreConfigurationConditionType = constants.RestoreConfigurationConditionType

	// ReasonRestoreStarted indicates restore execution has started.
	ReasonRestoreStarted = "RestoreStarted"

	// ReasonRestoreIdentityConfiguration describes how the generated restore workload receives cloud identity.
	ReasonRestoreIdentityConfiguration = "RestoreIdentityConfiguration"

	// ReasonRestoreJobCreated indicates the restore Job was created successfully.
	ReasonRestoreJobCreated = "RestoreJobCreated"

	// ReasonRestoreExecutionUnknown indicates the controller cannot prove whether
	// a committed restore Job ran and will not recreate it automatically.
	ReasonRestoreExecutionUnknown = "RestoreExecutionUnknown"

	// ReasonRestoreFailed indicates the restore operation failed.
	ReasonRestoreFailed = "RestoreFailed"

	// ReasonRestoreCompleted indicates the restore operation completed successfully.
	ReasonRestoreCompleted = "RestoreCompleted"

	ReasonTargetBootstrapTimedOut = "TargetBootstrapTimedOut"
	ReasonTargetIdentityMismatch  = "TargetIdentityMismatch"
	ReasonDestinationRejected     = "DestinationRejected"
	ReasonTargetCollision         = "TargetCollision"
	ReasonTargetStorageChanged    = "TargetStorageChanged"
	ReasonTargetUnavailable       = "TargetUnavailable"

	// ReasonRestoreSucceeded indicates the restore operation succeeded.
	ReasonRestoreSucceeded = "RestoreSucceeded"

	// ReasonOperationLockBlocked indicates restore is waiting for another operation to release the cluster lock.
	ReasonOperationLockBlocked = constants.ReasonOperationLockBlocked

	// ReasonOperationLockLost indicates restore lost the cluster lock while running.
	ReasonOperationLockLost = "OperationLockLost"

	// ReasonOperationLockOverride indicates a force override cleared an existing operation lock.
	ReasonOperationLockOverride = "OperationLockOverride"

	// ComponentRestore is the component name for restore resources.
	ComponentRestore = "restore"
)
