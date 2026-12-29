package workload

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

// ResolveInitContainerImage returns the configured init image or the
// operator default shared by voter, reader and Green Pods.
func ResolveInitContainerImage(config *openbaov1alpha1.InitContainerConfig) (string, error) {
	if config != nil && config.Image != "" {
		return config.Image, nil
	}

	image, err := constants.DefaultInitImage()
	if err != nil {
		return "", operatorerrors.WrapPermanentConfig(operatorerrors.WithReason(
			constants.ReasonHelperImageConfigurationInvalid,
			fmt.Errorf(
				"default init container image is unavailable; set spec.initContainer.image explicitly or configure OPERATOR_VERSION in the operator Deployment: %w",
				err,
			),
		))
	}

	return image, nil
}
