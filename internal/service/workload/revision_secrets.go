package workload

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func (m *Manager) secretMetadata(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := m.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, metadata); err != nil {
		return nil, err
	}
	return metadata, nil
}

func (m *Manager) checkSecretPrerequisites(ctx context.Context, cluster *api.OpenBaoCluster, spec StatefulSetSpec) error {
	// Check the selected key, including a legacy generated key that still
	// takes precedence over a credentials reference. Never issue a new key.
	if spec.verifyGeneratedSecrets && usesStaticSeal(cluster) &&
		(spec.staticUnsealSecret != "" || cluster.Spec.Unseal == nil || cluster.Spec.Unseal.CredentialsSecretRef == nil) {
		if err := m.checkGeneratedSecret(ctx, cluster, resourceidentity.UnsealSecretName(cluster)); err != nil {
			return err
		}
	}
	if !cluster.Spec.TLS.Enabled || usesACMEMode(cluster) {
		return nil
	}
	server := resourceidentity.TLSServerSecretName(cluster)
	if mode := cluster.Spec.TLS.Mode; spec.verifyGeneratedSecrets && (mode == "" || mode == api.TLSModeOperatorManaged) {
		if err := m.checkGeneratedSecret(ctx, cluster, cluster.Name+constants.SuffixTLSCA); err != nil {
			return err
		}
		return m.checkGeneratedSecret(ctx, cluster, server)
	}
	if _, err := m.secretMetadata(ctx, cluster.Namespace, server); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: TLS server Secret %s/%s not found; cannot create StatefulSet (waiting for TLS reconciliation or external provider)", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, server)
		}
		return fmt.Errorf("failed to get TLS server Secret %s/%s: %w", cluster.Namespace, server, err)
	}
	return nil
}

func (m *Manager) checkGeneratedSecret(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	metadata, err := m.secretMetadata(ctx, cluster.Namespace, name)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: generated Secret %s/%s is missing", ErrStatefulSetPrerequisitesMissing, cluster.Namespace, name)
	}
	if err != nil {
		return fmt.Errorf("check generated Secret %s/%s: %w", cluster.Namespace, name, err)
	}
	return resourceownership.RequireManagedControllerOwnerProof("publish Green StatefulSet", metadata, cluster,
		api.GroupVersion.WithKind("OpenBaoCluster"))
}
