//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/kubebao/openbao-operator/test/utils"
)

// The shared action supplies the image. The test binary supplies spec.version,
// including for the per-run SoftHSM image whose tag is not an OpenBao version.
func TestE2EFixtureDefaultOpenBaoVersion(t *testing.T) {
	t.Setenv("E2E_OPENBAO_VERSION", "")
	t.Setenv(envEnableSoftHSMSuite, "false")
	require.Equal(t, defaultOpenBaoVersion, suiteOpenBaoVersion())
	var suites struct {
		Versions struct {
			OpenBao struct {
				Image string `yaml:"defaultImage"`
			} `yaml:"openbao"`
		} `yaml:"versions"`
	}
	// Ginkgo can leave the process in the repository root after a live test.
	root, err := utils.GetProjectDir()
	require.NoError(t, err)
	dir := filepath.Join(root, "test", "e2e")
	data, err := os.ReadFile(filepath.Join(dir, "suites.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &suites))
	require.Equal(t, "ghcr.io/openbao/openbao:"+defaultOpenBaoVersion, suites.Versions.OpenBao.Image)

	t.Setenv(envEnableSoftHSMSuite, "true")
	require.Equal(t, softHSMOpenBaoVersion, suiteOpenBaoVersion())
	dockerfile, err := os.ReadFile(filepath.Join(dir, "images", "openbao-softhsm", "Dockerfile"))
	require.NoError(t, err)
	require.Contains(t, string(dockerfile), "ARG OPENBAO_BASE_IMAGE=openbao/openbao:"+softHSMOpenBaoVersion+"@sha256:")

	t.Setenv("E2E_OPENBAO_VERSION", "2.7.3")
	require.Equal(t, "2.7.3", suiteOpenBaoVersion())
}

func TestE2EFixtureHardenedSignedSuiteHint(t *testing.T) {
	t.Setenv(envEnableSoftHSMSuite, "false")
	signed := hardenedSignedSuiteHint()
	require.Contains(t, signed, "E2E_OPENBAO_VERSION="+defaultOpenBaoVersion)
	require.Contains(t, signed, envOpenBaoImage+"=ghcr.io/openbao/openbao:"+defaultOpenBaoVersion)

	t.Setenv(envEnableSoftHSMSuite, " true ")
	softHSM := hardenedSignedSuiteHint()
	require.NotContains(t, softHSM, "E2E_OPENBAO_VERSION=")
	require.NotContains(t, softHSM, "ghcr.io/openbao/openbao:")
	require.Contains(t, softHSM, softHSMOpenBaoVersion)
}

func TestE2EFixtureTwoStepUpgradeVersions(t *testing.T) {
	t.Setenv("E2E_UPGRADE_SEQUENCE", "")
	// Pair overrides cannot supply a three-version sequence.
	for _, key := range []string{"E2E_UPGRADE_FROM_VERSION", "E2E_BLUEGREEN_UPGRADE_FROM_VERSION"} {
		t.Setenv(key, "2.6.4")
	}
	for _, key := range []string{"E2E_UPGRADE_TO_VERSION", "E2E_BLUEGREEN_UPGRADE_TO_VERSION"} {
		t.Setenv(key, "2.7.2")
	}
	got, err := twoStepUpgradeVersions()
	require.NoError(t, err)
	require.Equal(t, [3]string{"2.6.3", "2.6.4", "2.6.5"}, got)

	t.Setenv("E2E_UPGRADE_SEQUENCE", "2.6.4,2.6.5,2.7.2")
	got, err = twoStepUpgradeVersions()
	require.NoError(t, err)
	require.Equal(t, [3]string{"2.6.4", "2.6.5", "2.7.2"}, got)

	t.Setenv("E2E_UPGRADE_SEQUENCE", "2.6.4,2.7.2")
	_, err = twoStepUpgradeVersions()
	require.Error(t, err)
}

func TestE2EFixtureStrategySwitchUpgradeVersions(t *testing.T) {
	t.Setenv("E2E_UPGRADE_SEQUENCE", "")
	got, err := strategySwitchUpgradeVersions()
	require.NoError(t, err)
	require.Equal(t, [3]string{"2.6.3", "2.6.4", "2.6.5"}, got)

	t.Setenv("E2E_UPGRADE_SEQUENCE", "2.6.4,2.7.0,2.7.2")
	got, err = strategySwitchUpgradeVersions()
	require.NoError(t, err)
	require.Equal(t, [3]string{"2.6.4", "2.7.0", "2.7.2"}, got)

	t.Setenv("E2E_UPGRADE_SEQUENCE", "2.5.5,2.6.4,2.7.2")
	_, err = strategySwitchUpgradeVersions()
	require.ErrorContains(t, err, "BlueGreen step")
	_, err = twoStepUpgradeVersions()
	require.ErrorContains(t, err, "RollingUpdate step")
}
