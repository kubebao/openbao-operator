package provisioner

import (
	appprovisioner "github.com/kubebao/openbao-operator/internal/app/provisioner"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func (r *NamespaceProvisionerReconciler) tenantRuntime() appprovisioner.TenantRuntime {
	return appprovisioner.TenantRuntime{
		Client:                   r.Client,
		APIReader:                r.APIReader,
		AdmissionTracker:         r.AdmissionTracker,
		Recorder:                 r.Recorder,
		Provisioner:              r.Provisioner,
		OperatorNamespace:        r.OperatorNamespace,
		ConditionTypeProvisioned: constants.TenantProvisionedConditionType,
		RequeueShort:             constants.RequeueShort,
		RequeueStandard:          constants.RequeueStandard,
	}
}
