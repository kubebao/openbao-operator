package constants

// SSA field managers.
const (
	FieldOwnerOpenBaoOperator = "openbao-operator"
	FieldOwnerStatus          = "openbao-status-controller"
	FieldOwnerWorkloadStatus  = "openbao-workload-controller"
	FieldOwnerAdminOpsStatus  = "openbao-adminops-controller"
	FieldOwnerWorkloadScale   = "openbao-workload-scale"
	FieldOwnerVoterRollout    = "openbao-voter-rollout"
	// FieldOwnerAPIMigration recreated the StatefulSets of clusters that moved
	// from openbao.org to kubebao.org with the 0.7 tool.
	FieldOwnerAPIMigration = "kubebao-api-migration"
)
