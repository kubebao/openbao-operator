package workload

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// resolveStaticUnsealSource returns the generated static key Secret when it takes
// precedence over spec.unseal.credentialsSecretRef. An empty result keeps the
// Secret the cluster spec selects. It returns an error if that choice could
// mount a different key than the cluster already uses.
func (m *Manager) resolveStaticUnsealSource(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	existing *appsv1.StatefulSet, spec StatefulSetSpec,
) (string, error) {
	if !usesStaticSeal(cluster) {
		return "", nil
	}
	if cluster.Spec.Unseal == nil || cluster.Spec.Unseal.CredentialsSecretRef == nil {
		if spec.verifyGeneratedUnsealKey {
			return "", m.requireGeneratedUnsealKey(ctx, cluster)
		}
		return "", nil
	}
	generated, err := m.staticUnsealSecretName(ctx, logger, cluster)
	if err != nil {
		return "", err
	}
	selected := generated
	if selected == "" {
		selected = cluster.Spec.Unseal.CredentialsSecretRef.Name
	}
	return generated, m.checkStaticUnsealMounts(ctx, cluster, existing, statefulSetNameForSpec(cluster, spec), selected)
}

// staticUnsealSecretName returns the operator-generated static key Secret when
// it already belongs to the cluster. Earlier releases ignored
// spec.unseal.credentialsSecretRef for static seals; honoring it on such a
// cluster would mount a different key and leave OpenBao sealed. An empty result
// keeps the referenced Secret.
func (m *Manager) staticUnsealSecretName(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	name := resourceidentity.UnsealSecretName(cluster)
	metadata, err := m.secretMetadata(ctx, cluster.Namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to check generated unseal Secret %s/%s: %w", cluster.Namespace, name, err)
	}
	// A key retained from a different cluster must not override the reference.
	// If either record identifies this cluster, require both before choosing.
	if !resourceownership.HasOwnerProof(metadata, cluster) {
		return "", nil
	}
	if err := requireGeneratedKeyOwner("use existing unseal", metadata, cluster); err != nil {
		return "", err
	}

	logger.V(1).Info("Keeping the operator-generated static unseal key; spec.unseal.credentialsSecretRef is ignored", "secret", name)
	return name, nil
}

// requireGeneratedUnsealKey covers Green, which AdminOps publishes without the
// Bootstrap check that precedes the voter and reader pools.
func (m *Manager) requireGeneratedUnsealKey(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	name := resourceidentity.UnsealSecretName(cluster)
	metadata, err := m.secretMetadata(ctx, cluster.Namespace, name)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: generated Secret %s/%s is missing", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, name)
	}
	if err != nil {
		return fmt.Errorf("failed to check generated unseal Secret %s/%s: %w", cluster.Namespace, name, err)
	}
	return requireGeneratedKeyOwner("publish Green StatefulSet with", metadata, cluster)
}

func (m *Manager) secretMetadata(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	return metadata, m.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, metadata)
}

func requireGeneratedKeyOwner(action string, metadata *metav1.PartialObjectMetadata, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if err := resourceownership.RequireManagedControllerOwnerProof(action, metadata, cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")); err != nil {
		return fmt.Errorf("%w: %w", portopenbao.ErrStaticUnsealSourceUnverified, err)
	}
	return nil
}

// checkStaticUnsealMounts compares the selected Secret with the mounts already
// published. They still identify the original key if its Secret or ownership
// records are lost.
func (m *Manager) checkStaticUnsealMounts(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, existing *appsv1.StatefulSet, target, selected string,
) error {
	if existing.Name != "" {
		if err := requireStaticUnsealMount(existing, selected); err != nil {
			return err
		}
	}
	voter := resourceidentity.VoterStatefulSetName(cluster, portworkload.ResolveVoterTopology(cluster).ActiveRevision)
	if target != voter {
		active, err := m.staticUnsealPool(ctx, cluster, voter)
		if err != nil {
			return err
		}
		if active == nil {
			return fmt.Errorf("%w: voter StatefulSet %s/%s is missing", portopenbao.ErrStaticUnsealSourceUnverified, cluster.Namespace, voter)
		}
		return requireStaticUnsealMount(active, selected)
	}
	// A matching voter can proceed even if another pool has the wrong mount.
	// That pool waits on its own check, so an administrator can still remove it.
	if existing.Name != "" {
		return nil
	}
	// The voter is being recreated. A reader or Green can be the last record of
	// the original key, even after the read pool was disabled in the spec.
	pools := []string{resourceidentity.ReadReplicaStatefulSetName(cluster)}
	if bg := cluster.Status.BlueGreen; bg != nil && bg.GreenRevision != "" {
		pools = append(pools, resourceidentity.VoterStatefulSetName(cluster, bg.GreenRevision))
	}
	for _, name := range pools {
		pool, err := m.staticUnsealPool(ctx, cluster, name)
		if err != nil {
			return err
		}
		if pool == nil || !recordsStaticUnsealMount(pool, cluster) {
			continue
		}
		if err := requireStaticUnsealMount(pool, selected); err != nil {
			return err
		}
	}
	return nil
}

// recordsStaticUnsealMount reports whether pool can identify the original key.
// Incomplete or conflicting ownership still counts, so the voter waits. A
// controller reference with no owner annotation and no operator label does not:
// the operator never publishes a StatefulSet that way.
func recordsStaticUnsealMount(pool *appsv1.StatefulSet, cluster *openbaov1alpha1.OpenBaoCluster) bool {
	if !resourceownership.HasOwnerProof(pool, cluster) {
		return false
	}
	if _, annotated := pool.Annotations[constants.AnnotationOpenBaoOwnerUID]; annotated {
		return true
	}
	for key, value := range pool.Labels {
		if strings.HasPrefix(key, "openbao.org/") ||
			key == constants.LabelAppManagedBy && value == constants.LabelValueAppManagedByOpenBaoOperator {
			return true
		}
	}
	return false
}

func (m *Manager) staticUnsealPool(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, name string) (*appsv1.StatefulSet, error) {
	set := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: name}, set); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("check static unseal mount on StatefulSet %s/%s: %w", cluster.Namespace, name, err)
	}
	return set, nil
}

func requireStaticUnsealMount(set *appsv1.StatefulSet, selected string) error {
	mounted := "no Secret"
	if volume, ok := statefulSetVolume(set, unsealVolumeName); ok && volume.Secret != nil {
		if volume.Secret.SecretName == selected {
			return nil
		}
		mounted = fmt.Sprintf("Secret %q", volume.Secret.SecretName)
	}
	return fmt.Errorf("%w: cannot verify the selected static unseal Secret against StatefulSet %s/%s: selected Secret %q, mounted %s",
		portopenbao.ErrStaticUnsealSourceUnverified, set.Namespace, set.Name, selected, mounted)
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
