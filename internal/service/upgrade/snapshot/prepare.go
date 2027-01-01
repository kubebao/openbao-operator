package snapshot

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// ResolvePreUpgradeSnapshotExecutorDigest resolves and verifies the helper
// image digest used for pre-upgrade snapshot Jobs.
func ResolvePreUpgradeSnapshotExecutorDigest(
	ctx context.Context,
	logger logr.Logger,
	verifier imageverify.Verifier,
	cluster *openbaov1alpha1.OpenBaoCluster,
	failureReason string,
	failureMessage string,
) (string, error) {
	executorImage, err := resolveBackupExecutorImage(cluster)
	if err != nil {
		return "", fmt.Errorf("failed to determine pre-upgrade snapshot executor image: %w", err)
	}

	return upgrade.VerifyOperatorImageDigest(
		ctx,
		logger,
		verifier,
		cluster,
		executorImage,
		failureReason,
		failureMessage,
	)
}

func resolveBackupExecutorImage(cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	if cluster.Spec.Backup != nil && strings.TrimSpace(cluster.Spec.Backup.Image) != "" {
		return cluster.Spec.Backup.Image, nil
	}
	image, err := constants.DefaultBackupImage()
	if err != nil {
		return "", operatorerrors.WrapPermanentConfig(operatorerrors.WithReason(
			constants.ReasonHelperImageConfigurationInvalid,
			fmt.Errorf(
				"default backup executor image is unavailable; set spec.backup.image explicitly or configure OPERATOR_VERSION in the operator Deployment: %w",
				err,
			),
		))
	}
	return image, nil
}

// EnsureRuntime bootstraps the shared backup runtime needed for pre-upgrade
// snapshot Jobs.
func EnsureRuntime(ctx context.Context, runtime portbackup.PreUpgradeSnapshotRuntime, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if runtime == nil {
		return fmt.Errorf("backup runtime is not configured")
	}
	if err := runtime.EnsureServiceAccount(ctx, cluster); err != nil {
		return fmt.Errorf("failed to ensure backup ServiceAccount: %w", err)
	}
	if err := runtime.EnsureRBAC(ctx, cluster); err != nil {
		return fmt.Errorf("failed to ensure backup RBAC: %w", err)
	}
	return nil
}
