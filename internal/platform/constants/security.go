package constants

const (
	// PodRegistrationAPIGroup and PodRegistrationResource identify a virtual RBAC resource.
	// The API server serves no endpoint for it.
	PodRegistrationAPIGroup = "admission.kubebao.org"
	PodRegistrationResource = "podregistrations"
	// VerbRegisterPod marks a workload identity subject to service-registration admission.
	VerbRegisterPod = "register-pod"
)

// Stable user/group IDs pinned by container security contexts.
const (
	UserOpenBao  int64 = 100
	GroupOpenBao int64 = 1000

	UserBackup  int64 = 1000
	GroupBackup int64 = 1000

	UserNonRoot int64 = 65532
)
