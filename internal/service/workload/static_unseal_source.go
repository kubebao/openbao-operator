package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// staticUnsealSecretName returns the operator-generated static key Secret when
// it already belongs to the cluster. Earlier releases ignored
// spec.unseal.credentialsSecretRef for static seals; honoring it on such a
// cluster would mount a different key and leave OpenBao sealed. An empty result
// keeps the referenced Secret.
func (m *Manager) staticUnsealSecretName(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	if !usesStaticSeal(cluster) || cluster.Spec.Unseal == nil || cluster.Spec.Unseal.CredentialsSecretRef == nil {
		return "", nil
	}

	name := resourceidentity.UnsealSecretName(cluster)
	metadata, err := m.secretMetadata(ctx, cluster.Namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to check generated unseal Secret %s/%s: %w", cluster.Namespace, name, err)
	}
	// A retained key from a different cluster must not override a reference.
	// If either record identifies this cluster, require both before using it.
	if !resourceownership.HasOwnerProof(metadata, cluster) {
		return "", nil
	}
	if err := resourceownership.RequireManagedControllerOwnerProof("use existing unseal Secret", metadata, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return "", err
	}

	logger.V(1).Info("Keeping the operator-generated static unseal key; spec.unseal.credentialsSecretRef is ignored", "secret", name)
	return name, nil
}

// A legacy voter may still mount the generated key even if all proof has been
// lost. Never publish a different key to another pool or a new revision.
func (m *Manager) checkStaticUnsealMount(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
	existing *appsv1.StatefulSet, spec StatefulSetSpec,
) error {
	if !usesStaticSeal(cluster) || cluster.Spec.Unseal == nil || cluster.Spec.Unseal.CredentialsSecretRef == nil {
		return nil
	}
	selected := spec.staticUnsealSecret
	if selected == "" {
		selected = cluster.Spec.Unseal.CredentialsSecretRef.Name
	}
	if existing.Name != "" {
		if err := requireStaticUnsealMount(existing, selected); err != nil {
			return err
		}
	}
	voter := statefulSetNameWithRevision(cluster, BlueGreenActiveRevision(cluster))
	if voter == statefulSetNameForSpec(cluster, spec) {
		if existing.Name != "" {
			return nil
		}
		// During recovery the reader may be the last record of the original
		// key, even after the read pool was disabled in the spec.
		reader := &appsv1.StatefulSet{}
		key := types.NamespacedName{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
		if err := m.reader.Get(ctx, key, reader); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("check static unseal mount on reader StatefulSet %s: %w", key, err)
		}
		if !resourceownership.HasOwnerProof(reader, cluster) {
			return nil
		}
		return requireStaticUnsealMount(reader, selected)
	}
	active := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: voter}, active); err != nil {
		return fmt.Errorf("check static unseal mount on voter StatefulSet %s/%s: %w", cluster.Namespace, voter, err)
	}
	return requireStaticUnsealMount(active, selected)
}

func requireStaticUnsealMount(sts *appsv1.StatefulSet, selected string) error {
	volume, ok := statefulSetVolume(sts, unsealVolumeName)
	if ok && volume.Secret != nil && volume.Secret.SecretName == selected {
		return nil
	}
	return fmt.Errorf("cannot verify the selected static unseal Secret against StatefulSet %s/%s", sts.Namespace, sts.Name)
}

// overrideStaticUnsealSecret points the static unseal volume at secretName.
func overrideStaticUnsealSecret(volumes []corev1.Volume, secretName string) {
	if secretName == "" {
		return
	}
	for i := range volumes {
		if volumes[i].Name == unsealVolumeName && volumes[i].Secret != nil {
			volumes[i].Secret.SecretName = secretName
		}
	}
}
