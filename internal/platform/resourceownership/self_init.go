package resourceownership

import (
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// CheckSelfInitCompletionMarker reports whether the ConfigMap records self-init
// completion and returns an error if the marker lacks trusted ownership.
func CheckSelfInitCompletionMarker(action string, configMap *corev1.ConfigMap, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if len(configMap.Data) != 1 || configMap.Data[constants.OpenBaoConfigFileName] != constants.CompletedSelfInitConfig {
		return false, nil
	}

	ownerGVK := openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")
	err := RequireManagedControllerOwnerProof(action, configMap, cluster, ownerGVK)
	if err == nil {
		return true, nil
	}

	// Legacy markers lack the owner UID annotation but carry the exact
	// controller reference and managed labels. Accept them only as read-only proof.
	if _, annotated := configMap.Annotations[constants.AnnotationOpenBaoOwnerUID]; annotated ||
		!HasExactControllerOwnerReference(configMap, cluster, ownerGVK) {
		return false, err
	}
	for key, value := range resourceidentity.Labels(cluster) {
		if configMap.Labels[key] != value {
			return false, err
		}
	}
	return true, nil
}
