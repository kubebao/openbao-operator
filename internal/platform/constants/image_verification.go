package constants

// Image verification failure policies.
const (
	ImageVerificationFailurePolicyBlock = "Block"
)

// Condition reasons for image verification failures.
const (
	ReasonImageVerificationFailed                = "ImageVerificationFailed"
	ReasonInitContainerImageVerificationFailed   = "InitContainerImageVerificationFailed"
	ReasonBackupExecutorImageVerificationFailed  = "BackupExecutorImageVerificationFailed"
	ReasonUpgradeExecutorImageVerificationFailed = "UpgradeExecutorImageVerificationFailed"
	ReasonRestoreExecutorImageVerificationFailed = "RestoreExecutorImageVerificationFailed"

	ReasonPreUpgradeBackupImageVerificationFailed = "PreUpgradeBackupImageVerificationFailed"
	ReasonHelperImageConfigurationInvalid         = "HelperImageConfigurationInvalid"
)
