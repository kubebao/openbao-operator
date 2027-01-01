package snapshot

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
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
	executorImage, err := portbackup.ExecutorImage(cluster)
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
