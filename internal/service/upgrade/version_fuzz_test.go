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
	f.Add("2.7.0", "2.7.0-rc.2")
	f.Add("2.5.0", "2.6.0-rc.1")
	f.Add("2.7.0+build.2", "2.7.0+build.1")
	f.Add("invalid", "2.7.0")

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
		switch {
		case toVer.Compare(fromVer) < 0:
			if reason != ReasonDowngradeBlocked {
				t.Fatalf("expected downgrade rejection for %q to %q, got %v", from, to, err)
			}
		case isPre26Version(fromVer) && !isPre26Version(toVer):
			if reason != ReasonUpgradeVersionIncompatible {
				t.Fatalf("expected incompatible upgrade from %q to %q, got %v", from, to, err)
			}
		case err != nil:
			t.Fatalf("expected to allow %q to %q, got %v", from, to, err)
		}
	})
}
