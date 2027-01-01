package upgrade

import (
	"fmt"

	"github.com/go-logr/logr"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	platformsemver "github.com/kubebao/openbao-operator/internal/platform/semver"
)

// ValidateUpgradeTargetVersion enforces version-policy rules for a requested
// target version while logging non-blocking warnings for higher-risk upgrades.
func ValidateUpgradeTargetVersion(logger logr.Logger, currentVersion, targetVersion string) error {
	target, err := platformsemver.Parse(targetVersion)
	if err != nil {
		return operatorerrors.WithReason(
			ReasonInvalidVersion,
			operatorerrors.WrapPermanentConfig(fmt.Errorf(MessageInvalidVersion+": %w", targetVersion, err)),
		)
	}

	if currentVersion == "" {
		return nil
	}

	current, err := platformsemver.Parse(currentVersion)
	if err != nil {
		logger.V(1).Info("Skipping version-change classification due to unparsable current version",
			"currentVersion", currentVersion,
			"targetVersion", targetVersion,
			"error", fmt.Errorf("invalid 'from' version: %w", err))
		return nil
	}

	if target.Compare(current) < 0 {
		logger.Info("Downgrade detected and blocked",
			"from", currentVersion,
			"to", targetVersion)
		return operatorerrors.WithReason(
			ReasonDowngradeBlocked,
			operatorerrors.WrapPermanentConfig(fmt.Errorf(MessageDowngradeBlocked, currentVersion, targetVersion)),
		)
	}

	// The forwarding protocol changes at 2.6, including its prereleases.
	if isPre26Version(current) && !isPre26Version(target) {
		return operatorerrors.WithReason(
			ReasonUpgradeVersionIncompatible,
			operatorerrors.WrapPermanentConfig(fmt.Errorf(MessageUpgradeVersionIncompatible, currentVersion, targetVersion)),
		)
	}

	if target.Major() != current.Major() {
		logger.Info("Major version upgrade detected; proceed with caution",
			"from", currentVersion,
			"to", targetVersion)
	} else if target.Minor()-current.Minor() > 1 {
		logger.Info("Minor version skip detected; some intermediate versions may be skipped",
			"from", currentVersion,
			"to", targetVersion)
	}

	return nil
}

func isPre26Version(v *platformsemver.Version) bool {
	return v.Major() < 2 || v.Major() == 2 && v.Minor() < 6
}
