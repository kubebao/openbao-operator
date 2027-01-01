package upgrade

import (
	"testing"

	"github.com/go-logr/logr"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

func FuzzParseVersionAndCompareVersions(f *testing.F) {
	f.Add("2.4.0", "2.4.1")
	f.Add("v2.4.0-rc1", "2.4.0")
	f.Add("", "2.4")

	f.Fuzz(func(t *testing.T, from, to string) {
		fromVer, fromErr := semver.Parse(from)
		if fromErr == nil {
			if err := ValidateUpgradeTargetVersion(logr.Discard(), "", from); err != nil {
				t.Fatalf("ValidateVersion(%q) error = %v after ParseVersion succeeded", from, err)
			}
			roundTrip, err := semver.Parse(fromVer.String())
			if err != nil {
				t.Fatalf("round-trip ParseVersion(%q) error = %v", fromVer.String(), err)
			}
			if roundTrip.String() != fromVer.String() {
				t.Fatalf("version round-trip mismatch: got %q want %q", roundTrip.String(), fromVer.String())
			}
		}

		toVer, toErr := semver.Parse(to)
		if toErr == nil {
			if err := ValidateUpgradeTargetVersion(logr.Discard(), "", to); err != nil {
				t.Fatalf("ValidateVersion(%q) error = %v after ParseVersion succeeded", to, err)
			}
			roundTrip, err := semver.Parse(toVer.String())
			if err != nil {
				t.Fatalf("round-trip ParseVersion(%q) error = %v", toVer.String(), err)
			}
			if roundTrip.String() != toVer.String() {
				t.Fatalf("version round-trip mismatch: got %q want %q", roundTrip.String(), toVer.String())
			}
		}

		err := ValidateUpgradeTargetVersion(logr.Discard(), from, to)
		reason, _ := operatorerrors.Reason(err)
		if toErr != nil {
			if reason != ReasonInvalidVersion {
				t.Fatalf("expected invalid target %q, got %v", to, err)
			}
			return
		}
		if fromErr != nil {
			if err != nil {
				t.Fatalf("expected to allow invalid current %q, got %v", from, err)
			}
			return
		}
		change := compareVersions(fromVer, toVer)
		isDowngrade := reason == ReasonDowngradeBlocked
		switch change {
		case VersionChangeNone:
			if isDowngrade {
				t.Fatalf("identical versions cannot be a downgrade")
			}
		case VersionChangeDowngrade:
			if !isDowngrade {
				t.Fatalf("downgrade classification inconsistent")
			}
		case VersionChangePatch, VersionChangeMinor, VersionChangeMajor:
			if isDowngrade {
				t.Fatalf("upgrade classification inconsistent for %v", change)
			}
		default:
			t.Fatalf("unexpected version change %q", change)
		}
	})
}
