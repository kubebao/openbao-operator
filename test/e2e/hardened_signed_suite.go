//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"strings"

	"github.com/onsi/ginkgo/v2"
)

const (
	envEnableHardenedSignedSuite = "E2E_ENABLE_HARDENED_SIGNED_SUITE"
	envOpenBaoImage              = "E2E_OPENBAO_IMAGE"
	envHardenedConfigInitImage   = "E2E_HARDENED_CONFIG_INIT_IMAGE"
	envHardenedUpgradeImage      = "E2E_HARDENED_UPGRADE_EXECUTOR_IMAGE"
	envUpgradeExecutorImage      = "E2E_UPGRADE_EXECUTOR_IMAGE"

	defaultSignedUpgradeExecutorImage = "ghcr.io/kubebao/openbao-upgrade:edge"
)

func requireHardenedSignedSuite() {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv(envEnableHardenedSignedSuite)), "true") {
		ginkgo.Skip(fmt.Sprintf(
			"Set E2E_OPENBAO_VERSION to match the signed OpenBao image. "+
				"For example, use %s=true E2E_OPENBAO_VERSION=%s %s=ghcr.io/openbao/openbao:%s %s=ghcr.io/kubebao/openbao-init:edge",
			envEnableHardenedSignedSuite, defaultOpenBaoVersion,
			envOpenBaoImage, defaultOpenBaoVersion, envHardenedConfigInitImage,
		))
	}

	if strings.TrimSpace(os.Getenv(envOpenBaoImage)) == "" ||
		strings.TrimSpace(os.Getenv(envHardenedConfigInitImage)) == "" {
		ginkgo.Fail(fmt.Sprintf(
			"%s=true requires both %s and %s to be set",
			envEnableHardenedSignedSuite,
			envOpenBaoImage,
			envHardenedConfigInitImage,
		))
	}
}

func hardenedSignedUpgradeExecutorImage() string {
	if image := envOrDefault(envHardenedUpgradeImage, ""); strings.TrimSpace(image) != "" {
		return image
	}
	return envOrDefault(envUpgradeExecutorImage, defaultSignedUpgradeExecutorImage)
}
