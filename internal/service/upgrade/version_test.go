package upgrade

import (
	"encoding/json"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

func TestValidateUpgradeTargetVersion(t *testing.T) {
	const (
		downgrade = "Downgrade detected and blocked"
		major     = "Major version upgrade detected"
		skip      = "Minor version skip detected"
	)
	for _, tt := range []struct {
		from, to, reason, log string
	}{
		{"", "v2.4.0-rc1", "", ""},
		{"", "", ReasonInvalidVersion, ""},
		{"", "2.4", ReasonInvalidVersion, ""},
		{"custom", "latest", ReasonInvalidVersion, ""},
		{"custom", "2.7.0", "", ""},
		{"2.4.0", "2.4.x", ReasonInvalidVersion, ""},
		{"2.4.0", "2.4.0", "", ""},
		{"v2.4.0", "2.4.0", "", ""},
		{"2.4.0", "2.4.5", "", ""},
		{"2.4.5", "2.5.0", "", ""},
		{"2.4.0-rc1", "2.4.0", "", ""},
		{"2.4.0", "2.4.0-rc1", ReasonDowngradeBlocked, downgrade},
		{"2.4.0-rc.2", "2.4.0-rc.10", "", ""},
		{"2.4.0-rc.10", "2.4.0-rc.2", ReasonDowngradeBlocked, downgrade},
		{"2.4.0+build.2", "2.4.0+build.1", "", ""},
		{"2.4.5", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"2.6.0", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"3.0.0", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"2.4.0", "2.6.0", ReasonUpgradeVersionIncompatible, ""},
		{"2.4.0", "3.6.0", ReasonUpgradeVersionIncompatible, ""},
		{"1.9.9", "2.0.0", "", major},
		{"2.6.0", "2.8.0", "", skip},
		{"2.6.0", "2.10.0", "", skip},
		{"2.6.0", "3.10.0", "", major},
	} {
		t.Run(tt.from+" to "+tt.to, func(t *testing.T) {
			var logs []string
			logger := funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{})
			err := ValidateUpgradeTargetVersion(logger, tt.from, tt.to)
			if tt.reason == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
				reason, ok := operatorerrors.Reason(err)
				require.True(t, ok)
				require.Equal(t, tt.reason, reason)
			}
			if tt.log == "" {
				require.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			var entry struct{ Msg, From, To string }
			require.NoError(t, json.Unmarshal([]byte(logs[0]), &entry))
			require.Contains(t, entry.Msg, tt.log)
			require.Equal(t, tt.from, entry.From)
			require.Equal(t, tt.to, entry.To)
		})
	}
}
