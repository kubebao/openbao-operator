package workload

import (
	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// PublicServiceRequired includes the backend shared by Ingress and Gateway.
// A restored cluster only exposes a Service when the administrator requests it.
func PublicServiceRequired(c *api.OpenBaoCluster) bool {
	return c.Spec.Service != nil || (c.Annotations[constants.AnnotationRestoreOrigin] == "" &&
		((c.Spec.Ingress != nil && c.Spec.Ingress.Enabled) || (c.Spec.Gateway != nil && c.Spec.Gateway.Enabled)))
}

// ACMEChallengeRequired reports whether the ACME client needs a challenge endpoint.
func ACMEChallengeRequired(c *api.OpenBaoCluster) bool {
	tls := &c.Spec.TLS
	return tls.Enabled && tls.Mode == api.TLSModeACME && tls.ACME != nil
}

// RevisionService is an endpoint that must follow a BlueGreen promotion.
// An optional Service still needs to drain if it selects the previous voters.
type RevisionService struct {
	Name     string
	Required bool
}

// RevisionServices lists the endpoints shared by both revisions.
func RevisionServices(c *api.OpenBaoCluster) [2]RevisionService {
	return [2]RevisionService{
		{resourceidentity.PublicServiceName(c), PublicServiceRequired(c)},
		{resourceidentity.ACMEServiceName(c), ACMEChallengeRequired(c)},
	}
}

// ServiceSelector selects only the serving revision while two voter pools can coexist.
func (v VoterTopology) ServiceSelector(c *api.OpenBaoCluster) map[string]string {
	selector := resourceidentity.ServicePodSelector(c)
	if v.BlueGreen {
		if v.ActiveRevision != "" {
			selector[constants.LabelOpenBaoRevision] = v.ActiveRevision
		} else if v.ControllerRevision != "" {
			selector[appsv1.ControllerRevisionHashLabelKey] = v.ControllerRevision
		}
	}
	return selector
}
