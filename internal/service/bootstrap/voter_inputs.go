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
	configbuilder "github.com/kubebao/openbao-operator/internal/adapter/config"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// CheckPublishedVoterInputs verifies the bootstrap inputs that a replacement
// voter would use. The desired spec can already name another provider.
// Scale-down must not publish requests or generate unseal material.
func (m *Manager) CheckPublishedVoterInputs(
	ctx context.Context, cluster *api.OpenBaoCluster, pod *corev1.PodSpec, content string,
) error {
	required, files := publishedSealKeys(pod)
	for _, volume := range pod.Volumes {
		switch volume.Name {
		case constants.VolumeConfigInit:
			if err := m.checkPublishedSelfInit(ctx, cluster, volume.ConfigMap); err != nil {
				return err
			}
		case constants.VolumeUnseal, constants.VolumeSealCredentials, constants.VolumeTLS:
			source := volume.Secret
			if source == nil || source.SecretName == "" {
				return fmt.Errorf("expected a Secret for voter volume %q", volume.Name)
			}
			if ptr.Deref(source.Optional, false) {
				continue
			}
			if volume.Name != constants.VolumeSealCredentials {
				if err := m.checkPublishedMount(ctx, cluster, source.SecretName); err != nil {
					return err
				}
				continue
			}
			req := required[source.SecretName]
			if err := req.addMountedKeys(source, files, content); err != nil {
				return err
			}
			required[source.SecretName] = req
		}
	}
	for _, name := range slices.Sorted(maps.Keys(required)) {
		if err := m.checkPublishedCredentials(ctx, cluster, name, required[name]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) checkPublishedSelfInit(ctx context.Context, cluster *api.OpenBaoCluster, source *corev1.ConfigMapVolumeSource) error {
	if source == nil || source.Name != resourceidentity.ConfigInitMapName(cluster) || len(source.Items) != 0 {
		return fmt.Errorf("unexpected self-init ConfigMap in the published voter template")
	}
	observed, completed, err := m.observeSelfInitConfig(ctx, cluster)
	if err != nil {
		return err
	}
	if !completed || observed.DeletionTimestamp != nil {
		return fmt.Errorf("waiting for the completed self-init ConfigMap %s/%s", cluster.Namespace, source.Name)
	}
	return nil
}

// Check static unseal keys and TLS mounts without retrieving Secret data.
func (m *Manager) checkPublishedMount(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := m.readPublishedSecret(ctx, cluster, name, metadata); err != nil {
		return err
	}
	if name == resourceidentity.UnsealSecretName(cluster) {
		return resourceownership.RequirePublishedInputOwnerProof("use existing unseal Secret", metadata, cluster)
	}
	return nil
}

// The provisioner can revoke read access to a previous reference before
// the rollout finishes. Wait for access to the input the voter will mount.
func (m *Manager) readPublishedSecret(ctx context.Context, cluster *api.OpenBaoCluster, name string, obj client.Object) error {
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: name}
	err := m.reader.Get(ctx, key, obj)
	if apierrors.IsForbidden(err) {
		cfg := cluster.Spec.Unseal
		if !isOperatorManagedSystemSecretName(name) && (cfg == nil || cfg.CredentialsSecretRef == nil || cfg.CredentialsSecretRef.Name != name) {
			return fmt.Errorf("cannot read published voter Secret %s. Restore the previous unseal reference until the rollout finishes", key)
		}
		// The provisioner may still be reconciling the restored reference.
		return fmt.Errorf("cannot read published voter Secret %s: %w", key, err)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("check voter Secret %s: %w", key, err)
	}
	if err != nil || obj.GetDeletionTimestamp() != nil {
		return fmt.Errorf("required voter Secret %s is unavailable", key)
	}
	return nil
}

type publishedCredentials struct {
	keys                         []string
	ociConfig                    string
	googleApplicationCredentials string
}

// If Kubernetes projects the whole Secret, the Pod environment and the
// seal block in the published configuration identify the files it uses.
func (req *publishedCredentials) addMountedKeys(source *corev1.SecretVolumeSource, files publishedCredentials, content string) error {
	if len(source.Items) != 0 {
		for _, item := range source.Items {
			req.keys = append(req.keys, item.Key)
		}
		return nil
	}
	paths, err := configbuilder.PublishedSealFiles(content, files.googleApplicationCredentials)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if key, mounted := mountedSealCredentialsKey(path); mounted {
			req.keys = append(req.keys, key)
		}
	}
	req.keys = append(req.keys, files.keys...)
	req.ociConfig = files.ociConfig
	return nil
}

// Some provider settings are optional to Kubernetes even though the published
// authentication method requires them. Azure workload identity publishes a
// literal client ID and omits the client Secret selector.
func requiredSealEnv(name string, ref *corev1.SecretKeySelector) bool {
	switch name {
	case portopenbao.EnvBaoHSMPIN, "AZURE_TENANT_ID", "AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY":
		return true
	}
	return !ptr.Deref(ref.Optional, false)
}

func publishedSealKeys(pod *corev1.PodSpec) (map[string]publishedCredentials, publishedCredentials) {
	required := make(map[string]publishedCredentials)
	var files publishedCredentials
	for _, container := range pod.Containers {
		if container.Name != constants.ContainerBao {
			continue
		}
		for _, env := range container.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				ref := env.ValueFrom.SecretKeyRef
				if requiredSealEnv(env.Name, ref) {
					req := required[ref.Name]
					req.keys = append(req.keys, ref.Key)
					required[ref.Name] = req
				}
				continue
			}
			switch env.Name {
			case "GOOGLE_APPLICATION_CREDENTIALS":
				files.googleApplicationCredentials = env.Value
			case "OCI_CONFIG_FILE":
				if key, mounted := mountedSealCredentialsKey(env.Value); mounted {
					files.keys = append(files.keys, key)
					files.ociConfig = key
				}
			}
		}
	}
	return required, files
}

func (m *Manager) checkPublishedCredentials(
	ctx context.Context, cluster *api.OpenBaoCluster, name string, req publishedCredentials,
) error {
	if name == "" || isOperatorManagedSystemSecretName(name) {
		return fmt.Errorf("invalid unseal credentials reference in the published voter template")
	}
	if len(req.keys) == 0 {
		return m.checkPublishedMount(ctx, cluster, name)
	}
	secret := &corev1.Secret{}
	if err := m.readPublishedSecret(ctx, cluster, name, secret); err != nil {
		return err
	}
	if req.ociConfig != "" {
		profile, err := parseOCIKMSDefaultProfile(secret.Data[req.ociConfig])
		file, mounted := mountedSealCredentialsKey(profile["key_file"])
		if err != nil || !mounted {
			return fmt.Errorf("required voter credentials Secret %s lacks a usable OCI key_file reference", client.ObjectKeyFromObject(secret))
		}
		req.keys = append(req.keys, file)
	}
	slices.Sort(req.keys)
	return requireSecretKeys(secret.Data, cluster.Namespace, name, "voter credentials", slices.Compact(req.keys)...)
}
