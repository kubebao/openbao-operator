package bluegreen

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const imageVerificationFailurePolicyWarn = "Warn"

func TestVerifyImageDigest_TableDriven(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		cluster        *openbaov1alpha1.OpenBaoCluster
		imageRef       string
		wantDigest     string
		wantErrSubstr  string
		expectNilError bool
	}{
		{
			name: "skips when verification is disabled",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Profile: openbaov1alpha1.ProfileDevelopment,
				},
			},
			imageRef:       "ghcr.io/openbao/openbao:2.5.0",
			wantDigest:     "",
			expectNilError: true,
		},
		{
			name: "skips when image reference is empty",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ImageVerification: &openbaov1alpha1.ImageVerificationConfig{
						Enabled:       true,
						FailurePolicy: constants.ImageVerificationFailurePolicyBlock,
					},
				},
			},
			imageRef:       "",
			wantDigest:     "",
			expectNilError: true,
		},
		{
			name: "warn policy continues on verifier failure",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ImageVerification: &openbaov1alpha1.ImageVerificationConfig{
						Enabled:       true,
						FailurePolicy: imageVerificationFailurePolicyWarn,
					},
				},
			},
			imageRef:       "ghcr.io/openbao/openbao:2.5.0",
			wantDigest:     "",
			expectNilError: true,
		},
		{
			name: "block policy fails on verifier failure",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					ImageVerification: &openbaov1alpha1.ImageVerificationConfig{
						Enabled:       true,
						FailurePolicy: constants.ImageVerificationFailurePolicyBlock,
					},
				},
			},
			imageRef:      "ghcr.io/openbao/openbao:2.5.0",
			wantDigest:    "",
			wantErrSubstr: "verify main image",
		},
	}

	mgr := &Manager{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotDigest, err := mgr.verifyImageDigest(
				context.Background(),
				logr.Discard(),
				tt.cluster,
				tt.imageRef,
				constants.ReasonImageVerificationFailed,
				"verify main image",
			)
			if gotDigest != tt.wantDigest {
				t.Fatalf("verifyImageDigest() digest = %q, want %q", gotDigest, tt.wantDigest)
			}

			if tt.expectNilError {
				if err != nil {
					t.Fatalf("verifyImageDigest() unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("verifyImageDigest() error = nil, want substring %q", tt.wantErrSubstr)
			}
			if tt.wantErrSubstr != "" && !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Fatalf("verifyImageDigest() error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
			}
		})
	}
}

func TestVerifyOperatorImageDigest_TableDriven(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		cluster        *openbaov1alpha1.OpenBaoCluster
		imageRef       string
		wantDigest     string
		wantErrSubstr  string
		expectNilError bool
	}{
		{
			name: "skips when operator verification is disabled",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Profile: openbaov1alpha1.ProfileDevelopment,
				},
			},
			imageRef:       "ghcr.io/kubebao/openbao-init:edge",
			wantDigest:     "",
			expectNilError: true,
		},
		{
			name: "warn policy continues on verifier failure",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					OperatorImageVerification: &openbaov1alpha1.ImageVerificationConfig{
						Enabled:       true,
						FailurePolicy: imageVerificationFailurePolicyWarn,
					},
				},
			},
			imageRef:       "ghcr.io/kubebao/openbao-init:edge",
			wantDigest:     "",
			expectNilError: true,
		},
		{
			name: "block policy fails on verifier failure",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					OperatorImageVerification: &openbaov1alpha1.ImageVerificationConfig{
						Enabled:       true,
						FailurePolicy: constants.ImageVerificationFailurePolicyBlock,
					},
				},
			},
			imageRef:      "ghcr.io/kubebao/openbao-init:edge",
			wantDigest:    "",
			wantErrSubstr: "verify operator image",
		},
	}

	mgr := &Manager{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotDigest, err := mgr.verifyOperatorImageDigest(
				context.Background(),
				logr.Discard(),
				tt.cluster,
				tt.imageRef,
				constants.ReasonInitContainerImageVerificationFailed,
				"verify operator image",
			)
			if gotDigest != tt.wantDigest {
				t.Fatalf("verifyOperatorImageDigest() digest = %q, want %q", gotDigest, tt.wantDigest)
			}

			if tt.expectNilError {
				if err != nil {
					t.Fatalf("verifyOperatorImageDigest() unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("verifyOperatorImageDigest() error = nil, want substring %q", tt.wantErrSubstr)
			}
			if tt.wantErrSubstr != "" && !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Fatalf("verifyOperatorImageDigest() error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
			}
		})
	}
}
