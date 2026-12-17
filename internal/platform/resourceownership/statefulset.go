package resourceownership

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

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
