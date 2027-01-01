package upgrade

import (
	"fmt"

	"github.com/go-logr/logr"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	platformsemver "github.com/kubebao/openbao-operator/internal/platform/semver"
)

// VersionChange represents the type of version change detected.
type VersionChange string

const (
	// VersionChangeNone indicates no version change.
	VersionChangeNone VersionChange = "None"
	// VersionChangePatch indicates a patch-level upgrade (e.g., 2.4.0 -> 2.4.1).
	VersionChangePatch VersionChange = "Patch"
	// VersionChangeMinor indicates a minor-level upgrade (e.g., 2.4.0 -> 2.5.0).
	VersionChangeMinor VersionChange = "Minor"
	// VersionChangeMajor indicates a major-level upgrade (e.g., 2.x -> 3.x).
	VersionChangeMajor VersionChange = "Major"
	// VersionChangeDowngrade indicates a version downgrade.
	VersionChangeDowngrade VersionChange = "Downgrade"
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

	change := compareVersions(current, target)
	if change == VersionChangeDowngrade {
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

	if change == VersionChangeMajor {
		logger.Info("Major version upgrade detected; proceed with caution",
			"from", currentVersion,
			"to", targetVersion)
	}
	if skipsMinor(current, target) {
		logger.Info("Minor version skip detected; some intermediate versions may be skipped",
			"from", currentVersion,
			"to", targetVersion)
	}

	return nil
}

func isPre26Version(v *platformsemver.Version) bool {
	return v.Major() < 2 || v.Major() == 2 && v.Minor() < 6
}

func skipsMinor(from, to *platformsemver.Version) bool {
	return from.Major() == to.Major() && to.Minor()-from.Minor() > 1
}

func compareVersions(from, to *platformsemver.Version) VersionChange {
	switch cmp := to.Compare(from); {
	case cmp < 0:
		return VersionChangeDowngrade
	case cmp == 0:
		return VersionChangeNone
	case to.Major() != from.Major():
		return VersionChangeMajor
	case to.Minor() != from.Minor():
		return VersionChangeMinor
	default:
		return VersionChangePatch
	}
}
