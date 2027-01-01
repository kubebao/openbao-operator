package constants

// Tenant RBAC object names created by the provisioner in each tenant namespace.
const (
	TenantRoleName        = "openbao-operator-tenant-role"
	TenantRoleBindingName = "openbao-operator-tenant-rolebinding"
)

// Shared reason strings used by tenant provisioner workflows and controllers.
const (
	ReasonTenantProvisioned            = "TenantProvisioned"
	ReasonTenantRBACCleaned            = "TenantRBACCleaned"
	ReasonTenantProvisioningBlocked    = "TenantProvisioningBlocked"
	ReasonTenantProvisioningFailed     = "TenantProvisioningFailed"
	ReasonTenantSecretRBACSynchronized = "TenantSecretRBACSynchronized"
)
