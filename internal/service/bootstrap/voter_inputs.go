package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

// PublishedVoterInputsReady checks the bootstrap inputs used by the next
// replacement. The desired spec can already refer to a different provider.
// Never generate unseal material or render new requests for this template.
func (m *Manager) PublishedVoterInputsReady(
	ctx context.Context, cluster *api.OpenBaoCluster, pod *corev1.PodSpec,
) (bool, error) {
	required := publishedSealKeys(pod)
	for _, volume := range pod.Volumes {
		switch volume.Name {
		case constants.VolumeConfigInit:
			ready, err := m.publishedSelfInitReady(ctx, cluster, volume.ConfigMap)
			if err != nil || !ready {
				return false, err
			}
		case constants.VolumeUnseal, constants.VolumeSealCredentials:
			source := volume.Secret
			if source == nil || source.SecretName == "" {
				return false, providerPrerequisitesError(fmt.Errorf("expected a Secret for voter volume %q", volume.Name))
			}
			if ptr.Deref(source.Optional, false) {
				continue
			}
			if volume.Name == constants.VolumeUnseal {
				if err := m.checkPublishedMount(ctx, cluster, source.SecretName); err != nil {
					return false, err
				}
				continue
			}
			// A full-volume mount still requires the Secret, even without
			// individual key selectors. Combine files and env for one read.
			keys := required[source.SecretName]
			for _, item := range source.Items {
				keys = append(keys, item.Key)
			}
			required[source.SecretName] = keys
		}
	}
	for _, name := range slices.Sorted(maps.Keys(required)) {
		if err := m.checkPublishedCredentials(ctx, cluster, name, required[name]); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (m *Manager) publishedSelfInitReady(
	ctx context.Context, cluster *api.OpenBaoCluster, source *corev1.ConfigMapVolumeSource,
) (bool, error) {
	if source == nil || source.Name != resourceidentity.ConfigInitMapName(cluster) || len(source.Items) != 0 {
		return false, providerPrerequisitesError(fmt.Errorf("unexpected self-init ConfigMap in the published voter template"))
	}
	observed, completed, err := m.observeSelfInitConfig(ctx, cluster)
	if err != nil || (observed != nil && observed.DeletionTimestamp != nil) {
		return false, err
	}
	if completed {
		return true, nil
	}
	if !selfInitCompletedInStatus(cluster) {
		return false, providerPrerequisitesError(fmt.Errorf("cannot confirm completion for self-init ConfigMap %s/%s", cluster.Namespace, source.Name))
	}
	if observed != nil {
		if observed.UID == "" || observed.ResourceVersion == "" {
			return false, fmt.Errorf("self-init ConfigMap %s/%s lacks a UID or resource version", cluster.Namespace, source.Name)
		}
		if err := resourceownership.RequireManagedControllerOwnerProof("retire voter self-init configuration", observed, cluster,
			api.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
			return false, err
		}
	}
	// Recheck the marker on another pass, including after a concurrent create.
	return false, m.applySelfInitConfigMap(ctx, cluster, observed, completedSelfInitConfig)
}

// Kubernetes mounts static keys. Never retrieve their contents.
func (m *Manager) checkPublishedMount(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := m.reader.Get(ctx, key, metadata); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("check voter Secret %s: %w", key, err)
	} else if err != nil || metadata.DeletionTimestamp != nil {
		return providerPrerequisitesError(fmt.Errorf("required voter Secret %s is unavailable", key))
	}
	if name == resourceidentity.UnsealSecretName(cluster) {
		return resourceownership.RequireManagedControllerOwnerProof("use existing unseal Secret", metadata, cluster,
			api.GroupVersion.WithKind("OpenBaoCluster"))
	}
	return nil
}

func publishedSealKeys(pod *corev1.PodSpec) map[string][]string {
	required := make(map[string][]string)
	for _, container := range pod.Containers {
		if container.Name != constants.ContainerBao {
			continue
		}
		for _, env := range container.Env {
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
				continue
			}
			ref := env.ValueFrom.SecretKeyRef
			if ptr.Deref(ref.Optional, false) {
				continue
			}
			required[ref.Name] = append(required[ref.Name], ref.Key)
		}
	}
	return required
}

func (m *Manager) checkPublishedCredentials(
	ctx context.Context, cluster *api.OpenBaoCluster, name string, keys []string,
) error {
	if name == "" || isOperatorManagedSystemSecretName(name) {
		return providerPrerequisitesError(fmt.Errorf("invalid unseal credentials reference in the published voter template"))
	}
	if len(keys) == 0 {
		return m.checkPublishedMount(ctx, cluster, name)
	}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	secret := &corev1.Secret{}
	if err := m.reader.Get(ctx, key, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("check voter credentials Secret %s: %w", key, err)
	} else if err != nil || secret.DeletionTimestamp != nil {
		return providerPrerequisitesError(fmt.Errorf("required voter credentials Secret %s is unavailable", key))
	}
	return providerPrerequisitesError(requireSecretKeys(secret.Data, cluster.Namespace, name, "voter credentials", keys...))
}
