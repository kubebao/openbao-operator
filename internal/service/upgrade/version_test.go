package upgrade

import (
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

func TestParseVersion(t *testing.T) {
	tests := []struct {
		name       string
		version    string
		wantMajor  int
		wantMinor  int
		wantPatch  int
		wantPrerel string
		wantBuild  string
		wantErr    bool
	}{
		{
			name:      "simple version",
			version:   "2.4.0",
			wantMajor: 2,
			wantMinor: 4,
			wantPatch: 0,
			wantErr:   false,
		},
		{
			name:      "with v prefix",
			version:   "v2.4.0",
			wantMajor: 2,
			wantMinor: 4,
			wantPatch: 0,
			wantErr:   false,
		},
		{
			name:       "with prerelease",
			version:    "2.4.0-rc1",
			wantMajor:  2,
			wantMinor:  4,
			wantPatch:  0,
			wantPrerel: "rc1",
			wantErr:    false,
		},
		{
			name:      "with build metadata",
			version:   "2.4.0+build123",
			wantMajor: 2,
			wantMinor: 4,
			wantPatch: 0,
			wantBuild: "build123",
			wantErr:   false,
		},
		{
			name:       "with prerelease and build",
			version:    "2.4.0-beta.1+build.456",
			wantMajor:  2,
			wantMinor:  4,
			wantPatch:  0,
			wantPrerel: "beta.1",
			wantBuild:  "build.456",
			wantErr:    false,
		},
		{
			name:    "empty string",
			version: "",
			wantErr: true,
		},
		{
			name:    "missing patch",
			version: "2.4",
			wantErr: true,
		},
		{
			name:    "too many parts",
			version: "2.4.0.1",
			wantErr: true,
		},
		{
			name:    "non-numeric major",
			version: "a.4.0",
			wantErr: true,
		},
		{
			name:    "non-numeric minor",
			version: "2.b.0",
			wantErr: true,
		},
		{
			name:    "non-numeric patch",
			version: "2.4.c",
			wantErr: true,
		},
		{
			name:    "negative major",
			version: "-1.4.0",
			wantErr: true,
		},
		{
			name:      "zero version",
			version:   "0.0.0",
			wantMajor: 0,
			wantMinor: 0,
			wantPatch: 0,
			wantErr:   false,
		},
		{
			name:      "large version numbers",
			version:   "999.999.999",
			wantMajor: 999,
			wantMinor: 999,
			wantPatch: 999,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := semver.Parse(tt.version)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseVersion(%q) error = %v, wantErr %v", tt.version, err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			if got.Major() != tt.wantMajor {
				t.Errorf("Major = %d, want %d", got.Major(), tt.wantMajor)
			}
			if got.Minor() != tt.wantMinor {
				t.Errorf("Minor = %d, want %d", got.Minor(), tt.wantMinor)
			}
			if got.Patch() != tt.wantPatch {
				t.Errorf("Patch = %d, want %d", got.Patch(), tt.wantPatch)
			}
			if got.Prerelease() != tt.wantPrerel {
				t.Errorf("Prerelease = %q, want %q", got.Prerelease(), tt.wantPrerel)
			}
			if got.Build() != tt.wantBuild {
				t.Errorf("Build = %q, want %q", got.Build(), tt.wantBuild)
			}
		})
	}
}

func TestValidateVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		wantErr bool
	}{
		{"valid simple", "2.4.0", false},
		{"valid with v", "v2.4.0", false},
		{"valid with prerelease", "2.4.0-rc1", false},
		{"invalid empty", "", true},
		{"invalid format", "2.4", true},
		{"invalid chars", "2.4.x", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUpgradeTargetVersion(logr.Discard(), "", tt.version)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateVersion(%q) error = %v, wantErr %v", tt.version, err, tt.wantErr)
			}
		})
	}
}

func TestValidateUpgradeTargetVersion(t *testing.T) {
	tests := []struct {
		name           string
		currentVersion string
		targetVersion  string
		wantErr        bool
		wantReason     string
	}{
		{
			name:           "valid upgrade",
			currentVersion: "2.4.4",
			targetVersion:  "2.5.0",
			wantErr:        false,
		},
		{
			name:           "blocks downgrade",
			currentVersion: "2.5.0",
			targetVersion:  "2.4.4",
			wantErr:        true,
			wantReason:     ReasonDowngradeBlocked,
		},
		{
			name:           "blocks invalid target version",
			currentVersion: "2.4.4",
			targetVersion:  "latest",
			wantErr:        true,
			wantReason:     ReasonInvalidVersion,
		},
		{
			name:           "allows a valid target with an unparsable current version",
			currentVersion: "custom",
			targetVersion:  "2.7.0",
		},
		{
			name:           "allows initial target with empty current version",
			currentVersion: "",
			targetVersion:  "2.5.0",
			wantErr:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUpgradeTargetVersion(logr.Discard(), tt.currentVersion, tt.targetVersion)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateUpgradeTargetVersion(%q, %q) error = %v, wantErr %v", tt.currentVersion, tt.targetVersion, err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
				t.Fatalf("expected permanent config error, got %v", err)
			}
			reason, ok := operatorerrors.Reason(err)
			if !ok {
				t.Fatalf("expected reasoned error, got %v", err)
			}
			if reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
		})
	}
}

func TestUpgradeVersionPolicy(t *testing.T) {
	const (
		downgrade = "Downgrade detected and blocked"
		major     = "Major version upgrade detected"
		skip      = "Minor version skip detected"
	)
	for _, tt := range []struct {
		from, to, reason, log string
	}{
		{"2.4.0", "2.4.1", "", ""},
		{"2.4.0", "2.4.5", "", ""},
		{"2.4.0", "2.5.0", "", ""},
		{"2.4.5", "2.5.0", "", ""},
		{"2.4.0", "3.0.0", ReasonUpgradeVersionIncompatible, ""},
		{"1.9.9", "2.0.0", "", major},
		{"2.4.5", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"2.5.0", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"3.0.0", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"2.4.0", "2.4.0", "", ""},
		{"v2.4.0", "2.4.0", "", ""},
		{"2.4.0-rc1", "2.4.0", "", ""},
		{"2.4.0", "2.4.0-rc1", ReasonDowngradeBlocked, downgrade},
		{"2.4.0-alpha", "2.4.0-beta", "", ""},
		{"2.4.0-rc.2", "2.4.0-rc.10", "", ""},
		{"2.4.0-rc.10", "2.4.0-rc.2", ReasonDowngradeBlocked, downgrade},
		{"2.4.0+build.1", "2.4.0+build.2", "", ""},
		{"invalid", "2.4.0", "", ""},
		{"2.4.0", "invalid", ReasonInvalidVersion, ""},
		{"2.4.1", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"3.0.0", "2.0.0", ReasonDowngradeBlocked, downgrade},
		{"2.4.0", "2.6.0", ReasonUpgradeVersionIncompatible, ""},
		{"2.4.0", "2.8.0", ReasonUpgradeVersionIncompatible, ""},
		{"2.4.0", "3.6.0", ReasonUpgradeVersionIncompatible, ""},
		{"2.6.0", "2.4.0", ReasonDowngradeBlocked, downgrade},
		{"invalid", "2.6.0", "", ""},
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
			} else {
				require.Len(t, logs, 1)
				require.Contains(t, logs[0], tt.log)
				require.Contains(t, logs[0], tt.from)
				require.Contains(t, logs[0], tt.to)
			}
		})
	}
}

func TestSemVer_String(t *testing.T) {
	tests := []struct {
		name string
		ver  string
		want string
	}{
		{
			name: "simple",
			ver:  "v2.4.0",
			want: "2.4.0",
		},
		{
			name: "with prerelease",
			ver:  "v2.4.0-rc1",
			want: "2.4.0-rc1",
		},
		{
			name: "with build",
			ver:  "v2.4.0+build123",
			want: "2.4.0+build123",
		},
		{
			name: "with both",
			ver:  "v2.4.0-beta+123",
			want: "2.4.0-beta+123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := semver.Parse(tt.ver)
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String(); got != tt.want {
				t.Errorf("SemVer.String() = %v, want %v", got, tt.want)
			}
		})
	}
}
