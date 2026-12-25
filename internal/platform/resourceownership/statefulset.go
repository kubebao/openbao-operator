package resourceownership

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// IsStatefulSetPod checks the controller reference and the current ordinal range.
func IsStatefulSetPod(pod *corev1.Pod, set *appsv1.StatefulSet) bool {
	if pod == nil || set == nil || !HasExactControllerOwnerReference(pod, set, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) {
		return false
	}
	ordinal, ok := resourceidentity.StatefulSetPodOrdinal(set.Name, pod.Name)
	if !ok {
		return false
	}
	start := int64(0)
	if set.Spec.Ordinals != nil {
		start = int64(set.Spec.Ordinals.Start)
	}
	return ordinal >= start && ordinal-start < int64(ptr.Deref(set.Spec.Replicas, 1))
}

// RecordsClusterHistory reports whether a surviving StatefulSet belongs to
// cluster and so shows earlier use. It returns an error if only some of its
// records identify cluster. Such a StatefulSet proves neither prior use nor its
// absence, so callers must wait. The result does not permit a mutation.
func RecordsClusterHistory(set client.Object, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	_, annotated := set.GetAnnotations()[constants.AnnotationOpenBaoOwnerUID]
	// Without a record that admission reserves for the operator, a namespace user
	// could have written the controller reference.
	if !annotated && !hasManagedResourceLabels(set) {
		return false, nil
	}
	// Labels name a cluster but not its UID. An earlier cluster can have used the
	// same name.
	if !HasOwnerProof(set, cluster) {
		return false, nil
	}
	// Releases before the owner UID annotation recorded only the labels.
	recorded := HasOwnerUIDAnnotation(set, cluster) ||
		!annotated && set.GetLabels()[constants.LabelOpenBaoCluster] == cluster.Name
	if recorded && HasExactControllerOwnerReference(set, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return true, nil
	}
	return false, fmt.Errorf("StatefulSet %s/%s has conflicting or incomplete ownership records for OpenBaoCluster %s with UID %q",
		set.GetNamespace(), set.GetName(), cluster.Name, cluster.UID)
}

// hasManagedResourceLabels matches the labels that the managed-resource
// admission policy protects.
func hasManagedResourceLabels(obj client.Object) bool {
	labels := obj.GetLabels()
	if labels[constants.LabelAppManagedBy] != constants.LabelValueAppManagedByOpenBaoOperator {
		return false
	}
	for key := range labels {
		if strings.HasPrefix(key, "openbao.org/") {
			return true
		}
	}
	return false
}
