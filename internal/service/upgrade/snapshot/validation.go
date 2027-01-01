package snapshot

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

// ValidatePreUpgradeSnapshotPrerequisites checks the backup target and the credentials the Job uses.
func ValidatePreUpgradeSnapshotPrerequisites(ctx context.Context, reader client.Reader, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster == nil || cluster.Spec.Backup == nil {
		return errors.New("backup configuration is required when preUpgradeSnapshot is enabled")
	}
	if cluster.Spec.Profile == openbaov1alpha1.ProfileHardened {
		if err := validateHardenedSnapshot(cluster); err != nil {
			return err
		}
	}
	role, token := portauth.EffectiveBackupAuth(cluster)
	if role != "" {
		return nil
	}
	if token == nil {
		return errors.New("backup authentication is required: either jwtAuthRole or tokenSecretRef must be set")
	}
	return ensureBackupTokenSecretExists(ctx, reader, cluster.Namespace, token.Name)
}

func validateHardenedSnapshot(cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster.Spec.Network == nil || len(cluster.Spec.Network.EgressRules) == 0 {
		return operatorerrors.WithReason(
			constants.ReasonNetworkEgressRulesRequired,
			operatorerrors.WrapPermanentConfig(errors.New("hardened profile with pre-upgrade snapshots enabled requires explicit spec.network.egressRules so backup Jobs can reach the object storage endpoint")),
		)
	}
	if !hardenedcontract.EgressRulesExplicit(cluster.Spec.Network.EgressRules) {
		return operatorerrors.WithReason(
			constants.ReasonSecurityViolation,
			operatorerrors.WrapPermanentConfig(errors.New("hardened profile requires spec.network.egressRules entries to be port-scoped and target explicit non-wildcard peers")),
		)
	}
	if violation := hardenedcontract.EvaluateStorageTarget("Backup", cluster.Spec.Backup.Target); violation != nil {
		return operatorerrors.WithReason(
			violation.Reason,
			operatorerrors.WrapPermanentConfig(errors.New(violation.Message)),
		)
	}
	return nil
}

func ensureBackupTokenSecretExists(ctx context.Context, c client.Reader, namespace, secretName string) error {
	if c == nil {
		return fmt.Errorf("client is required to validate backup token Secret %s/%s", namespace, secretName)
	}

	secretKey := types.NamespacedName{
		Namespace: namespace,
		Name:      secretName,
	}

	secret := &corev1.Secret{}
	if err := c.Get(ctx, secretKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("backup token Secret %s/%s not found", namespace, secretName)
		}
		return fmt.Errorf("failed to get backup token Secret %s/%s: %w", namespace, secretName, err)
	}

	return nil
}
