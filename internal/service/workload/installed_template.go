package workload

import (
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	appsv1 "k8s.io/api/apps/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Compare a fresh render with the stored template before copying any locked
// fields from the existing StatefulSet. Preserve only the bootstrap identity
// and the format of the configuration key chosen at first publication.
func matchesInstalledTemplate(c *api.OpenBaoCluster, spec StatefulSetSpec, desired, actual *appsv1.StatefulSet) bool {
	if actual.Name != desired.Name || actual.Namespace != c.Namespace || !ptr.Equal(actual.Spec.Replicas, desired.Spec.Replicas) || actual.Spec.ServiceName != desired.Spec.ServiceName {
		return false
	}
	if c.Annotations[constants.AnnotationRestoreOrigin] == "" {
		bindConfig(actual, desired, configMapNameForSpec(c, spec))
	}
	expected := &desired.Spec.Template
	if id := actual.Annotations[constants.AnnotationBootstrapCreationID]; id != "" {
		expected.Annotations[constants.AnnotationBootstrapCreationID] = id
	}
	return equality.Semantic.DeepEqual(portworkload.StoredTemplate(expected), portworkload.StoredTemplate(&actual.Spec.Template))
}
