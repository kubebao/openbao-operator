package workload

import (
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

// RevisionService identifies an endpoint to check before accepting a handoff.
type RevisionService struct {
	Name     string
	Required bool
}

// RevisionServices lists the endpoints that must select the serving voters.
func RevisionServices(c *api.OpenBaoCluster) [2]RevisionService {
	return [2]RevisionService{
		{resourceidentity.PublicServiceName(c), PublicServiceRequired(c)},
		{resourceidentity.ACMEServiceName(c), ACMEChallengeRequired(c)},
	}
}
