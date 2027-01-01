package upgrade

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

func FuzzValidateUpgradeTargetVersion(f *testing.F) {
	f.Add("2.4.0", "2.4.1")
	f.Add("v2.4.0-rc1", "2.4.0")
	f.Add("", "2.4")
	f.Add("2.7.0", "2.7.0-rc.2")
	f.Add("2.5.0", "2.6.0-rc.1")
	f.Add("2.7.0+build.2", "2.7.0+build.1")
	f.Add("invalid", "2.7.0")
	f.Add("invalid", "latest")

	// The first possible 2.6 prerelease already uses the new protocol.
	boundary, err := semver.Parse("2.6.0-0")
	require.NoError(f, err)
	f.Fuzz(func(t *testing.T, from, to string) {
		current, currentErr := semver.Parse(from)
		target, targetErr := semver.Parse(to)
		err := ValidateUpgradeTargetVersion(logr.Discard(), from, to)
		var want string
		switch {
		case targetErr != nil:
			want = ReasonInvalidVersion
		case currentErr != nil:
			require.NoError(t, err)
			return
		case current.Compare(target) > 0:
			want = ReasonDowngradeBlocked
		case current.Compare(boundary) < 0 && target.Compare(boundary) >= 0:
			want = ReasonUpgradeVersionIncompatible
		default:
			require.NoError(t, err)
			return
		}
		require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
		reason, ok := operatorerrors.Reason(err)
		require.True(t, ok)
		require.Equal(t, want, reason)
	})
}
