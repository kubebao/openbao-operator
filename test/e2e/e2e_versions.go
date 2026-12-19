//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"strings"

	"github.com/kubebao/openbao-operator/test/e2e/upgradeversions"
)

const (
	defaultOpenBaoVersion        = "2.7.4"
	defaultRestoreOpenBaoVersion = defaultOpenBaoVersion
	// The API migration suite uses this same image with 2.6 plugin registration.
	softHSMOpenBaoVersion = "2.6.5"

	// Both single-hop strategies use the same patch pair. Separate scenarios
	// cover the 2.6 to 2.7 migration and the pre-2.6 protocol boundary.
	defaultUpgradeFromVersion          = "2.7.2"
	defaultUpgradeToVersion            = defaultOpenBaoVersion
	defaultBlueGreenUpgradeFromVersion = defaultUpgradeFromVersion
	defaultBlueGreenUpgradeToVersion   = defaultUpgradeToVersion
)

var (
	openBaoVersion       string
	openBaoImage         string
	apiServerCIDR        string
	apiServerEndpointIPs []string
)

func suiteOpenBaoVersion() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(envEnableSoftHSMSuite)), "true") {
		return envOrDefault("E2E_OPENBAO_VERSION", softHSMOpenBaoVersion)
	}
	return envOrDefault("E2E_OPENBAO_VERSION", defaultOpenBaoVersion)
}

func init() {
	openBaoVersion = suiteOpenBaoVersion()

	openBaoImage = strings.TrimSpace(os.Getenv("E2E_OPENBAO_IMAGE"))
	if openBaoImage == "" {
		openBaoImage = fmt.Sprintf("openbao/openbao:%s", openBaoVersion)
	}

	apiServerCIDR = strings.TrimSpace(os.Getenv("E2E_API_SERVER_CIDR"))
}

func blueGreenUpgradeFromVersion() string {
	return envOrDefault(
		"E2E_BLUEGREEN_UPGRADE_FROM_VERSION",
		envOrDefault("E2E_UPGRADE_FROM_VERSION", defaultBlueGreenUpgradeFromVersion),
	)
}

func blueGreenUpgradeToVersion() string {
	return envOrDefault(
		"E2E_BLUEGREEN_UPGRADE_TO_VERSION",
		envOrDefault("E2E_UPGRADE_TO_VERSION", defaultBlueGreenUpgradeToVersion),
	)
}

// twoStepUpgradeVersions is independent of the single-hop upgrade overrides.
func twoStepUpgradeVersions() ([3]string, error) {
	sequence := envOrDefault("E2E_UPGRADE_SEQUENCE", upgradeversions.DefaultSequence)
	return upgradeversions.Parse(sequence)
}

func strategySwitchUpgradeVersions() ([3]string, error) {
	sequence := envOrDefault("E2E_UPGRADE_SEQUENCE", upgradeversions.DefaultSequence)
	return upgradeversions.ParseStrategySwitch(sequence)
}
