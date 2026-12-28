package resourceownership

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

	err := RequirePublishedInputOwnerProof(action, configMap, cluster)
	return err == nil, err
}

// HasOwnedSelfInitRequests checks the identity, ownership and payload of a
// pending self-init ConfigMap. Check the completion marker first.
func HasOwnedSelfInitRequests(cluster *openbaov1alpha1.OpenBaoCluster, cm *corev1.ConfigMap) bool {
	return cm != nil && cm.DeletionTimestamp.IsZero() && cm.UID != "" && cm.ResourceVersion != "" &&
		len(cm.Data) == 1 && len(cm.BinaryData) == 0 && strings.TrimSpace(cm.Data[constants.OpenBaoConfigFileName]) != "" &&
		HasManagedControllerOwnerProof(cm, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
}

// RequirePublishedInputOwnerProof accepts legacy managed inputs for read-only
// checks. Mutations still require the owner UID annotation.
func RequirePublishedInputOwnerProof(action string, obj client.Object, cluster *openbaov1alpha1.OpenBaoCluster) error {
	ownerGVK := openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")
	err := RequireManagedControllerOwnerProof(action, obj, cluster, ownerGVK)
	if err == nil {
		return nil
	}

	// Managed-resource admission protects these labels on legacy inputs. A
	// conflicting annotation always takes precedence over the fallback.
	if !HasExactControllerOwnerReference(obj, cluster, ownerGVK) {
		return err
	}
	if _, annotated := obj.GetAnnotations()[constants.AnnotationOpenBaoOwnerUID]; annotated {
		return err
	}
	for key, value := range resourceidentity.Labels(cluster) {
		if obj.GetLabels()[key] != value {
			return err
		}
	}
	return nil
}
