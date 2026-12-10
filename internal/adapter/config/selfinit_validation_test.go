package config

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRenderSelfInitHCLRejectsInvalidBootstrapValues(t *testing.T) {
	const fileValue = `{"eval_source":"file","eval_type":"string"}`
	for _, tt := range []struct {
		name    string
		data    string
		when    string
		wantErr string
	}{
		{
			name:    "file-backed data value",
			data:    `{"value":` + fileValue + `}`,
			wantErr: "data: file-backed profile values are not allowed outside dataFrom",
		},
		{
			name:    "file-backed value in a nested list",
			data:    `{"items":[{"value":` + fileValue + `}]}`,
			wantErr: "data: file-backed profile values are not allowed outside dataFrom",
		},
		{
			name:    "file-backed condition",
			when:    fileValue,
			wantErr: "when: file-backed profile values are not allowed outside dataFrom",
		},
		{
			name:    "invalid top-level field name",
			data:    `{"display name":"sample"}`,
			wantErr: "top-level data field names must be valid HCL identifiers",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("selfinit-validation", "default")
			cluster.Spec.Version = testOpenBaoVersion264
			request := openbaov1alpha1.SelfInitRequest{
				Name:      "configure-example",
				Operation: openbaov1alpha1.SelfInitOperationUpdate,
				Path:      "sys/config/example",
			}
			if tt.data != "" {
				request.Data = &apiextensionsv1.JSON{Raw: []byte(tt.data)}
			}
			if tt.when != "" {
				request.When = &apiextensionsv1.JSON{Raw: []byte(tt.when)}
			}
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: true, Requests: []openbaov1alpha1.SelfInitRequest{request},
			}

			rendered, err := RenderSelfInitHCL(cluster, nil)
			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorContains(t, err, request.Name)
			require.Empty(t, rendered)
		})
	}
}

func TestRenderSelfInitHCLPreservesNestedDataKeys(t *testing.T) {
	cluster := newMinimalCluster("selfinit-data", "default")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{Enabled: true, Requests: []openbaov1alpha1.SelfInitRequest{{
		Name:      "configure-example",
		Operation: openbaov1alpha1.SelfInitOperationUpdate,
		Path:      "sys/config/example",
		Data:      &apiextensionsv1.JSON{Raw: []byte(`{"display-options":{"display name":"file"}}`)},
	}}}

	rendered, err := RenderSelfInitHCL(cluster, nil)
	require.NoError(t, err)
	_, diagnostics := hclsyntax.ParseConfig(rendered, "bootstrap.hcl", hcl.InitialPos)
	require.False(t, diagnostics.HasErrors(), "%s", diagnostics)
	require.Contains(t, string(rendered), `"display name" = "file"`)
}
