package certs

import (
	"context"
	"fmt"
	"maps"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

var tlsSecretOwnerGVK = openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")

func (m *Manager) ensureManagedSecretMetadata(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, secret *corev1.Secret) error {
	if err := resourceownership.RequireManagedControllerOwnerProof("use operator-managed TLS Secret", secret, cluster, tlsSecretOwnerGVK); err != nil {
		return err
	}
	before := secret.DeepCopy()

	if secret.Labels == nil {
		secret.Labels = make(map[string]string)
	}
	secret.Labels[constants.LabelAppManagedBy] = constants.LabelValueAppManagedByOpenBaoOperator
	secret.Labels[constants.LabelOpenBaoCluster] = cluster.Name

	if err := controllerutil.SetControllerReference(cluster, secret, m.scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	if err := resourceownership.SetOwnerUIDAnnotation(secret, cluster); err != nil {
		return err
	}

	if reflect.DeepEqual(before.Labels, secret.Labels) &&
		reflect.DeepEqual(before.Annotations, secret.Annotations) &&
		reflect.DeepEqual(before.OwnerReferences, secret.OwnerReferences) {
		return nil
	}

	if err := m.client.Patch(ctx, secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to patch Secret metadata %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

func (m *Manager) getSecret(ctx context.Context, namespace, name, description string) (*corev1.Secret, bool, error) {
	secret := &corev1.Secret{}
	err := m.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)
	if err == nil {
		return secret, true, nil
	}
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if apierrors.IsForbidden(err) {
		return nil, false, operatorerrors.WrapTransientKubernetesAPI(
			fmt.Errorf("failed to get %s %s/%s: %w", description, namespace, name, err),
		)
	}
	return nil, false, fmt.Errorf("failed to get %s %s/%s: %w", description, namespace, name, err)
}

func (m *Manager) writeOwnedSecret(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
	secret, observed *corev1.Secret, description string,
) error {
	resolvedCluster, err := resourceapply.ResolveOwnerIdentity(ctx, m.client, cluster)
	if err != nil {
		return err
	}
	// A missing Secret must be created. A rotation must update the same version
	// of the Secret that was checked, without looking up a replacement by name.
	const fieldOwner = "openbao-cert-manager"
	if observed == nil {
		if err := resourceapply.PrepareOwned(secret, resolvedCluster, m.scheme); err != nil {
			return err
		}
		if err := m.client.Create(ctx, secret, client.FieldOwner(fieldOwner)); err != nil {
			if apierrors.IsAlreadyExists(err) {
				err = operatorerrors.WrapTransientClusterState(err)
			}
			return fmt.Errorf("failed to create %s %s/%s: %w", description, secret.Namespace, secret.Name, err)
		}
	} else {
		if client.ObjectKeyFromObject(secret) != client.ObjectKeyFromObject(observed) {
			return fmt.Errorf("observed %s does not match %s/%s", description, secret.Namespace, secret.Name)
		}
		if err := resourceownership.RequireManagedControllerOwnerProof(
			"update "+description, observed, resolvedCluster, tlsSecretOwnerGVK,
		); err != nil {
			return err
		}
		if observed.ResourceVersion == "" {
			return fmt.Errorf("observed %s %s/%s has no resource version", description, observed.Namespace, observed.Name)
		}
		updated := observed.DeepCopy()
		updated.Type = secret.Type
		if updated.Data == nil {
			updated.Data = make(map[string][]byte, len(secret.Data))
		}
		maps.Copy(updated.Data, secret.Data)
		// Update is not an upsert. A deleted or replaced Secret must be observed again.
		if err := m.client.Update(ctx, updated, client.FieldOwner(fieldOwner)); err != nil {
			if apierrors.IsNotFound(err) || apierrors.IsConflict(err) || operatorerrors.IsTransientKubernetesAPI(err) {
				err = operatorerrors.WrapTransientKubernetesAPI(err)
			}
			return fmt.Errorf("failed to update %s %s/%s: %w", description, secret.Namespace, secret.Name, err)
		}
		secret = updated
	}
	return resourceownership.RequireManagedControllerOwnerProof("verify written "+description, secret, resolvedCluster, tlsSecretOwnerGVK)
}
