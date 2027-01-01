package semver

import (
	"math"
	"strconv"
	"testing"
)

func TestParse(t *testing.T) {
	oversized := strconv.FormatUint(math.MaxInt+1, 10)
	tests := []struct {
		name, version, want string
		major, minor        int
		prerelease, build   string
		wantErr             bool
	}{
		{name: "release", version: "2.5.0", want: "2.5.0", major: 2, minor: 5},
		{name: "v prefix", version: "v2.5.0", want: "2.5.0", major: 2, minor: 5},
		{name: "prerelease", version: "v2.4.0-rc1", want: "2.4.0-rc1", major: 2, minor: 4, prerelease: "rc1"},
		{name: "build", version: "v2.4.0+build123", want: "2.4.0+build123", major: 2, minor: 4, build: "build123"},
		{name: "prerelease and build", version: "v2.5.1-rc.1+build.7", want: "2.5.1-rc.1+build.7", major: 2, minor: 5, prerelease: "rc.1", build: "build.7"},
		{name: "zero", version: "0.0.0", want: "0.0.0"},
		{name: "large numbers", version: "999.999.999", want: "999.999.999", major: 999, minor: 999},
		{name: "missing patch", version: "2.5", wantErr: true},
		{name: "extra segment", version: "2.4.0.1", wantErr: true},
		{name: "non-numeric major", version: "a.4.0", wantErr: true},
		{name: "non-numeric minor", version: "2.b.0", wantErr: true},
		{name: "non-numeric patch", version: "2.4.c", wantErr: true},
		{name: "negative major", version: "-1.4.0", wantErr: true},
		{name: "oversized major", version: oversized + ".4.0", wantErr: true},
		{name: "oversized minor", version: "2." + oversized + ".0", wantErr: true},
		{name: "oversized patch", version: "2.4." + oversized, wantErr: true},
		{name: "leading zero segment", version: "2.05.0", wantErr: true},
		{name: "empty", version: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.version)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse(%q) error = %v, wantErr %v", tt.version, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got.String() != tt.want {
				t.Fatalf("Parse(%q).String() = %q, want %q", tt.version, got.String(), tt.want)
			}
			if got.Major() != tt.major || got.Minor() != tt.minor || got.Prerelease() != tt.prerelease || got.Build() != tt.build {
				t.Fatalf("Parse(%q) gave major %d, minor %d, prerelease %q, build %q", tt.version, got.Major(), got.Minor(), got.Prerelease(), got.Build())
			}
		})
	}
}

func TestCompareUsesSemVerPrecedence(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want int
	}{
		{name: "numeric patch", a: "2.5.10", b: "2.5.2", want: 1},
		{name: "alphabetic prerelease identifiers", a: "2.5.0-alpha", b: "2.5.0-beta", want: -1},
		{name: "numeric prerelease identifiers", a: "2.5.0-rc.10", b: "2.5.0-rc.2", want: 1},
		{name: "release after prerelease", a: "2.5.0", b: "2.5.0-rc.1", want: 1},
		{name: "build metadata ignored", a: "2.5.0+build.1", b: "2.5.0+build.2", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := Parse(tt.a)
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", tt.a, err)
			}
			b, err := Parse(tt.b)
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", tt.b, err)
			}
			if got := a.Compare(b); got != tt.want {
				t.Fatalf("%q Compare %q = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestAtLeast(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
		wantErr bool
	}{
		{name: "older", version: "2.4.4", want: false},
		{name: "target", version: "2.5.0", want: true},
		{name: "newer", version: "2.6.0", want: true},
		{name: "target prerelease", version: "2.5.0-rc.1", want: false},
		{name: "target with metadata", version: "2.5.0+build.1", want: true},
		{name: "invalid", version: "not-a-version", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := AtLeast(tt.version, 2, 5, 0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("AtLeast(%q) error = %v, wantErr %v", tt.version, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got != tt.want {
				t.Fatalf("AtLeast(%q) = %v, want %v", tt.version, got, tt.want)
			}
		})
	}
}

func TestSameVersion(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{name: "equal", a: "2.7.3", b: "2.7.3", want: true},
		{name: "v prefix on first", a: "v2.7.3", b: "2.7.3", want: true},
		{name: "v prefix on second", a: "2.7.3", b: "v2.7.3", want: true},
		{name: "different version", a: "v2.7.3", b: "2.7.2", want: false},
		{name: "build metadata counts", a: "2.7.3+build.1", b: "2.7.3+build.2", want: false},
		{name: "build metadata is not prerelease", a: "2.7.3+build.1", b: "2.7.3-build.1", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SameVersion(tt.a, tt.b); got != tt.want {
				t.Fatalf("SameVersion(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
