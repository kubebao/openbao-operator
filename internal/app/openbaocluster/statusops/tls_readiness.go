package statusops

import (
	"context"
	"crypto/x509"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/openbaotls"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	platformsemver "github.com/kubebao/openbao-operator/internal/platform/semver"
)

// EvaluateTLSReadiness evaluates the TLS assets that the operator can observe.
// The reader is the reconciler's cached Kubernetes API reader.
func EvaluateTLSReadiness(
	ctx context.Context,
	reader client.Reader,
	cluster *openbaov1alpha1.OpenBaoCluster,
) ConditionResult {
	if !cluster.Spec.TLS.Enabled {
		return ConditionResult{
			Status:  metav1.ConditionTrue,
			Reason:  ReasonDisabled,
			Message: "TLS is disabled",
		}
	}

	tlsMode := cluster.Spec.TLS.Mode
	if tlsMode == "" {
		tlsMode = openbaov1alpha1.TLSModeOperatorManaged
	}

	if tlsMode == openbaov1alpha1.TLSModeACME {
		return ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "TLS is managed by OpenBao via ACME; the operator does not evaluate certificate readiness",
		}
	}
	operatorManaged := tlsMode != openbaov1alpha1.TLSModeExternal
	ownerGVK := openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")

	// Check the CA TLS Secret first. Day-2 workflows depend on the cluster trust
	// bundle, not only the leaf certificate.
	caSecret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cluster.Name + constants.SuffixTLSCA,
	}, caSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return ConditionResult{
				Status:  metav1.ConditionFalse,
				Reason:  reasonTLSSecretMissing,
				Message: "CA TLS Secret is not present yet",
			}
		}
		return ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Failed to get CA TLS secret",
		}
	}
	if operatorManaged && !resourceownership.HasManagedControllerOwnerProof(caSecret, cluster, ownerGVK) {
		return managedTLSSecretOwnerProofFailure(caSecret.Name)
	}
	if err := openbaotls.ValidateCABundle(caSecret.Data["ca.crt"]); err != nil {
		return ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  reasonTLSSecretInvalid,
			Message: "CA TLS Secret is invalid: " + err.Error(),
		}
	}

	serverSecret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: cluster.Namespace,
		Name:      cluster.Name + constants.SuffixTLSServer,
	}, serverSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return ConditionResult{
				Status:  metav1.ConditionFalse,
				Reason:  reasonTLSSecretMissing,
				Message: "Server TLS Secret is not present yet",
			}
		}
		return ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  reasonUnknown,
			Message: "Failed to get TLS secret",
		}
	}

	if tlsMode == openbaov1alpha1.TLSModeExternal {
		leaf, err := openbaotls.ValidateExternalServerSecret(cluster, caSecret, serverSecret)
		if err != nil {
			return ConditionResult{
				Status:  metav1.ConditionFalse,
				Reason:  reasonTLSSecretInvalid,
				Message: "External TLS assets are invalid: " + err.Error(),
			}
		}
		if leaf.PublicKeyAlgorithm == x509.MLDSA {
			if err := validateMLDSAListener(cluster); err != nil {
				return ConditionResult{
					Status:  metav1.ConditionFalse,
					Reason:  reasonTLSSecretInvalid,
					Message: "External TLS assets are incompatible: " + err.Error(),
				}
			}
		}
		return ConditionResult{
			Status:  metav1.ConditionTrue,
			Reason:  reasonReady,
			Message: "TLS assets are provisioned and valid",
		}
	}

	if !resourceownership.HasManagedControllerOwnerProof(serverSecret, cluster, ownerGVK) {
		return managedTLSSecretOwnerProofFailure(serverSecret.Name)
	}
	if _, err := openbaotls.ValidateServerSecret(serverSecret); err != nil {
		return ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  reasonTLSSecretInvalid,
			Message: "Server TLS Secret is invalid: " + err.Error(),
		}
	}
	return ConditionResult{
		Status:  metav1.ConditionTrue,
		Reason:  reasonReady,
		Message: "TLS assets are provisioned",
	}
}

func managedTLSSecretOwnerProofFailure(name string) ConditionResult {
	return ConditionResult{
		Status: metav1.ConditionFalse,
		Reason: reasonTLSSecretInvalid,
		Message: fmt.Sprintf("Operator-managed TLS Secret %s requires a matching OpenBaoCluster controller reference "+
			"and openbao.org/owner-uid annotation", name),
	}
}

// Keep version compatibility in status so reconciliation can continue upgrading the cluster.
func validateMLDSAListener(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if config := cluster.Spec.Configuration; config != nil && config.Listener != nil {
		listener := config.Listener
		if listener.TLSMaxVersion == openbaov1alpha1.TLSVersion12 || (listener.TLSDisable != nil && *listener.TLSDisable) {
			return fmt.Errorf("an ML-DSA leaf certificate requires TLS 1.3 on the OpenBao listener")
		}
	}

	for _, version := range []struct {
		field string
		value string
	}{
		{field: "spec.version", value: cluster.Spec.Version},
		{field: "status.currentVersion", value: cluster.Status.CurrentVersion},
	} {
		if version.field == "status.currentVersion" && version.value == "" {
			continue
		}
		supported, err := platformsemver.AtLeast(version.value, 2, 7, 0)
		if err != nil {
			return fmt.Errorf("cannot evaluate %s for an ML-DSA leaf certificate: %w", version.field, err)
		}
		if !supported {
			return fmt.Errorf("an ML-DSA leaf certificate requires OpenBao 2.7.0 or later, but %s is %q", version.field, version.value)
		}
	}
	return nil
}
