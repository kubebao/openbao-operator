package backup

import (
	"fmt"
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

// ExecutorImage returns the backup executor image to use.
// If not specified in the cluster spec, returns the default image derived from
// OPERATOR_BACKUP_IMAGE_REPOSITORY and OPERATOR_VERSION environment variables.
func ExecutorImage(cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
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
