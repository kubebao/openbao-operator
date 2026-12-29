package security

import (
	"context"
	"regexp"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
)

type captureHelperVerifier struct {
	config imageverify.VerifyConfig
	called bool
}

func (v *captureHelperVerifier) Verify(_ context.Context, imageRef string, config imageverify.VerifyConfig) (string, error) {
	v.config = config
	v.called = true
	return imageRef, nil
}

func TestHelperVerificationDefaultsBindRepositoryToSigner(t *testing.T) {
	for _, owner := range []string{"kubebao", "dc-tec"} {
		for _, helper := range []string{"openbao-init", "openbao-backup", "openbao-upgrade"} {
			t.Run(owner+"/"+helper, func(t *testing.T) {
				cluster := &openbaov1alpha1.OpenBaoCluster{
					Spec: openbaov1alpha1.OpenBaoClusterSpec{Profile: openbaov1alpha1.ProfileHardened},
				}
				verifier := &captureHelperVerifier{}
				_, err := VerifyOperatorImageForCluster(context.Background(), verifier, cluster, "ghcr.io/"+owner+"/"+helper+":edge")
				if err != nil || !verifier.called {
					t.Fatalf("helper verification: called=%v, error=%v", verifier.called, err)
				}
				if verifier.config.IssuerRegExp != defaultGitHubOIDCIssuerRegExp {
					t.Fatalf("unexpected issuer: %q", verifier.config.IssuerRegExp)
				}
				subjects := regexp.MustCompile(verifier.config.SubjectRegExp)
				for _, signer := range []string{"kubebao", "dc-tec", "untrusted"} {
					for _, workflow := range []string{
						"release.yml@refs/tags/0.6.0",
						"publish-edge.yml@refs/heads/main",
						"publish-nightly.yml@refs/heads/main",
						"reusable-build.yml@refs/tags/0.5.1",
					} {
						subject := "https://github.com/" + signer + "/openbao-operator/.github/workflows/" + workflow
						if got, want := subjects.MatchString(subject), signer == owner; got != want {
							t.Errorf("subject %q: matched=%v, want=%v", subject, got, want)
						}
					}
				}
			})
		}
	}
}

func TestHelperVerificationDefaultsRejectUnrecognizedRepositories(t *testing.T) {
	for _, image := range []string{
		"ghcr.io/untrusted/openbao-init:edge",
		"ghcr.io/kubebao/openbao-init-extra:edge",
		"ghcr.io/kubebao/openbao-operator:edge",
		"example.com/kubebao/openbao-init:edge",
	} {
		t.Run(image, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{Profile: openbaov1alpha1.ProfileHardened},
			}
			verifier := &captureHelperVerifier{}
			_, err := VerifyOperatorImageForCluster(context.Background(), verifier, cluster, image)
			if err == nil || verifier.called {
				t.Fatalf("unrecognized repository: called=%v, error=%v", verifier.called, err)
			}
		})
	}
}

func TestImageVerificationFailurePolicy(t *testing.T) {
	if got := FailurePolicy(nil); got != "Block" {
		t.Fatalf("no policy: got %q, want Block", got)
	}
	for _, policy := range []string{"", "Block", "Warn", "warn", " Warn ", "unknown"} {
		want := "Block"
		if policy == "Warn" {
			want = "Warn"
		}
		if got := FailurePolicy(&openbaov1alpha1.ImageVerificationConfig{Enabled: true, FailurePolicy: policy}); got != want {
			t.Errorf("failurePolicy %q: got %q, want %q", policy, got, want)
		}
	}
}

func TestVerificationKeepsMainAndHelperSettingsSeparate(t *testing.T) {
	pullRefs := []corev1.LocalObjectReference{{Name: "helper-registry"}}
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Namespace = "team-a"
	cluster.Spec.ImageVerification = &openbaov1alpha1.ImageVerificationConfig{
		Enabled: true, PublicKey: " main-key ",
	}
	cluster.Spec.OperatorImageVerification = &openbaov1alpha1.ImageVerificationConfig{
		Enabled: true, Issuer: " issuer ", Subject: " helper ", ImagePullSecrets: pullRefs,
	}

	main, helper := &captureHelperVerifier{}, &captureHelperVerifier{}
	if _, err := VerifyImageForCluster(t.Context(), main, cluster, "openbao/openbao:2.4.4"); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyOperatorImageForCluster(t.Context(), helper, cluster, "ghcr.io/kubebao/openbao-upgrade:edge"); err != nil {
		t.Fatal(err)
	}
	wantMain := imageverify.VerifyConfig{Namespace: "team-a", PublicKey: "main-key"}
	wantHelper := imageverify.VerifyConfig{Namespace: "team-a", Issuer: "issuer", Subject: "helper", ImagePullSecrets: pullRefs}
	if diff := cmp.Diff(wantMain, main.config); diff != "" {
		t.Errorf("OpenBao verification (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantHelper, helper.config); diff != "" {
		t.Errorf("helper verification (-want +got):\n%s", diff)
	}
}
