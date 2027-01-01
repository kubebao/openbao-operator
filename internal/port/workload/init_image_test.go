package workload

import (
	"testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

func TestResolveInitContainerImage(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "1.2.3")
	for _, tt := range []struct {
		config *openbaov1alpha1.InitContainerConfig
		want   string
	}{
		{nil, "ghcr.io/kubebao/openbao-init:1.2.3"},
		{&openbaov1alpha1.InitContainerConfig{}, "ghcr.io/kubebao/openbao-init:1.2.3"},
		{&openbaov1alpha1.InitContainerConfig{Image: "ghcr.io/kubebao/openbao-init:edge"}, "ghcr.io/kubebao/openbao-init:edge"},
	} {
		if got, err := ResolveInitContainerImage(tt.config); err != nil || got != tt.want {
			t.Fatalf("ResolveInitContainerImage(%v) = %q, %v, want %q", tt.config, got, err, tt.want)
		}
	}
}

func TestResolveInitContainerImageWithoutDefault(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "")
	_, err := ResolveInitContainerImage(&openbaov1alpha1.InitContainerConfig{})
	if err == nil {
		t.Fatal("ResolveInitContainerImage() error = nil, want error")
	}

	if reason, ok := operatorerrors.Reason(err); !ok || reason != constants.ReasonHelperImageConfigurationInvalid {
		t.Fatalf("reason = %q,%v want %q,true", reason, ok, constants.ReasonHelperImageConfigurationInvalid)
	}
}
