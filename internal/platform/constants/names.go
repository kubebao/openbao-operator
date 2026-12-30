package constants

// Resource name suffixes used by the operator when creating per-cluster resources.
const (
	SuffixTLSCA     = "-tls-ca"
	SuffixTLSServer = "-tls-server"

	SuffixConfigMap      = "-config"
	SuffixRootToken      = "-root-token"
	SuffixUnsealKey      = "-unseal-key"
	SuffixServiceAccount = "-serviceaccount"

	SuffixBackupServiceAccount    = "-backup-serviceaccount"
	SuffixUpgradeServiceAccount   = "-upgrade-serviceaccount"
	SuffixRestoreServiceAccount   = "-restore-serviceaccount"
	SuffixAutopilotServiceAccount = "-autopilot-serviceaccount"

	PrefixRestoreJob   = "restore-"
	PrefixAutopilotJob = "autopilot-config-"
)

// Component names used for labeling and observability.
const (
	ComponentOpenBaoCluster  = "openbaocluster"
	ComponentBackup          = "backup"
	ComponentRestore         = "restore"
	ComponentUpgradeSnapshot = "upgrade-snapshot"
	ComponentAutopilot       = "autopilot"
	ComponentProvisioner     = "provisioner"
	ComponentController      = "controller"
)

// Well-known container and binary names used across the operator and helper binaries.
const (
	// ContainerBao is the name of the OpenBao container.
	ContainerBao = "openbao"

	// ContainerConfigInit renders the server configuration before startup.
	ContainerConfigInit = "bao-config-init"
	// BinaryBao is the name of the OpenBao binary.
	BinaryBao = "bao"
)

// Controller names for observability.
const (
	ControllerNameOpenBaoCluster = "openbaocluster"
	ControllerNameOpenBaoRestore = "openbaorestore"
)

// Lifecycle owns both reservations. It schedules its own retry after
// acquiring or releasing one.
const (
	UpgradeLockHolder = ControllerNameOpenBaoCluster + "/upgrade"
	BackupLockHolder  = ControllerNameOpenBaoCluster + "/backup"
)
