package constants

import (
	"strings"
	"testing"
)

func TestDefaultBackupImage_WithVersion(t *testing.T) {
	// Set the version using t.Setenv (auto-cleanup, no error checking needed)
	t.Setenv(EnvOperatorVersion, "1.2.3")

	// Clear any repo override
	t.Setenv(EnvOperatorBackupImageRepo, "")

	got, err := DefaultBackupImage()
	if err != nil {
		t.Fatalf("DefaultBackupImage() unexpected error: %v", err)
	}
	want := DefaultBackupImageRepository + ":1.2.3"
	if got != want {
		t.Errorf("DefaultBackupImage() = %v, want %v", got, want)
	}
}

func TestDefaultBackupImage_WithCustomRepo(t *testing.T) {
	t.Setenv(EnvOperatorVersion, "1.2.3")
	t.Setenv(EnvOperatorBackupImageRepo, "my-registry.io/custom-backup")

	got, err := DefaultBackupImage()
	if err != nil {
		t.Fatalf("DefaultBackupImage() unexpected error: %v", err)
	}
	want := "my-registry.io/custom-backup:1.2.3"
	if got != want {
		t.Errorf("DefaultBackupImage() = %v, want %v", got, want)
	}
}

func TestDefaultInitImage_WithVersion(t *testing.T) {
	t.Setenv(EnvOperatorVersion, "3.0.0")
	t.Setenv(EnvOperatorInitImageRepo, "")

	got, err := DefaultInitImage()
	if err != nil {
		t.Fatalf("DefaultInitImage() unexpected error: %v", err)
	}
	want := DefaultInitImageRepository + ":3.0.0"
	if got != want {
		t.Errorf("DefaultInitImage() = %v, want %v", got, want)
	}
}

func TestDefaultImage_ErrorsWithoutVersion(t *testing.T) {
	// Ensure OPERATOR_VERSION is not set
	t.Setenv(EnvOperatorVersion, "")

	// Test that each default image function returns error when version is missing.
	testCases := []struct {
		name string
		fn   func() (string, error)
	}{
		{"DefaultBackupImage", DefaultBackupImage},
		{"DefaultInitImage", DefaultInitImage},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.fn()
			if err == nil {
				t.Errorf("%s() should have returned error when OPERATOR_VERSION is not set, got %v", tc.name, got)
			}
		})
	}
}

func TestDefaultHelperImageReferenceOverride(t *testing.T) {
	for _, tc := range []struct {
		name, imageEnv, repoEnv string
		fn                      func() (string, error)
	}{
		{"init", EnvOperatorInitImage, EnvOperatorInitImageRepo, DefaultInitImage},
		{"backup", EnvOperatorBackupImage, EnvOperatorBackupImageRepo, DefaultBackupImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "ghcr.io/example/helper@sha256:" + strings.Repeat("a", 64)
			t.Setenv(tc.imageEnv, " "+want+" ")
			t.Setenv(tc.repoEnv, "example.com/other")
			t.Setenv(EnvOperatorVersion, "edge-0123456789ab")
			got, err := tc.fn()
			if err != nil || got != want {
				t.Fatalf("complete reference = %q, %v; want %q", got, err, want)
			}
			t.Setenv(EnvOperatorVersion, "")
			got, err = tc.fn()
			if err != nil || got != want {
				t.Fatalf("complete reference without version = %q, %v; want %q", got, err, want)
			}
			t.Setenv(tc.imageEnv, " ")
			t.Setenv(EnvOperatorVersion, "0.5.0")
			got, err = tc.fn()
			if err != nil || got != "example.com/other:0.5.0" {
				t.Fatalf("repository fallback = %q, %v", got, err)
			}
		})
	}
}
