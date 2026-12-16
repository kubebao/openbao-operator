package config

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// PublishedSealFiles returns seal file paths from the published configuration.
// Other attributes can contain private values.
// Keep source text and parser diagnostics out of status and events.
func PublishedSealFiles(content, googleApplicationCredentials string) ([]string, error) {
	file, diags := hclsyntax.ParseConfig([]byte(content), "config.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fmt.Errorf("cannot parse the published voter configuration")
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		return nil, fmt.Errorf("expected a native HCL voter configuration")
	}
	// A plugin can have the same name as a built-in seal. Its declaration
	// can follow the seal block in the published file.
	plugins := make(map[string]bool)
	for _, block := range body.Blocks {
		if block.Type == "plugin" && len(block.Labels) == 2 && block.Labels[0] == portopenbao.SealTypeKMSPlugin {
			plugins[block.Labels[1]] = true
		}
	}
	var paths []string
	for _, block := range body.Blocks {
		if block.Type != "seal" || len(block.Labels) != 1 {
			continue
		}
		var attributes []string
		switch block.Labels[0] {
		case portopenbao.SealTypeTransit:
			attributes = []string{"tls_ca_cert", "tls_client_cert", "tls_client_key"}
		case portopenbao.SealTypeGCPCKMS:
			attributes = []string{"credentials"}
		case portopenbao.SealTypeKMIP:
			attributes = []string{"client_cert", "client_key", "ca_cert"}
		}
		if plugins[block.Labels[0]] {
			paths = append(paths, publishedPluginFiles(block, attributes)...)
		}
		for _, name := range attributes {
			attr := block.Body.Attributes[name]
			if attr == nil {
				continue
			}
			value, diags := attr.Expr.Value(nil)
			if diags.HasErrors() || !value.IsKnown() || value.IsNull() || value.Type() != cty.String {
				return nil, fmt.Errorf("expected a file path for %s in the published seal configuration", name)
			}
			if block.Labels[0] == portopenbao.SealTypeGCPCKMS && value.AsString() != "" {
				// The wrapper reads the configured path before the SDK checks
				// GOOGLE_APPLICATION_CREDENTIALS.
				googleApplicationCredentials = ""
			}
			paths = append(paths, value.AsString())
		}
	}
	if googleApplicationCredentials != "" {
		paths = append(paths, googleApplicationCredentials)
	}
	return paths, nil
}

// Plugins define their own attribute names. Only literal file paths under
// the credentials mount identify inputs that the operator can verify.
func publishedPluginFiles(block *hclsyntax.Block, known []string) []string {
	var files []string
	for name, attr := range block.Body.Attributes {
		if slices.Contains(known, name) {
			continue
		}
		value, diags := attr.Expr.Value(nil)
		if diags.HasErrors() || !value.IsKnown() || value.IsNull() || value.Type() != cty.String {
			continue
		}
		file := path.Clean(strings.TrimSpace(value.AsString()))
		if strings.HasPrefix(file, constants.PathSealCredentials+"/") {
			files = append(files, file)
		}
	}
	slices.Sort(files)
	return files
}
