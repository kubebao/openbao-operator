package argocd

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	healthPage      = "../../../website/content/docs/configure/argocd-health.md"
	healthKeyPrefix = "resource.customizations.health."
)

func TestDocsMatchHealthChecks(t *testing.T) {
	scripts := map[string]string{}
	for _, script := range healthScripts(t) {
		kindDir, err := filepath.Rel(customizationsDir, filepath.Dir(script))
		require.NoError(t, err)
		group, kind := filepath.Split(kindDir)
		scripts[healthKeyPrefix+strings.TrimSuffix(group, "/")+"_"+kind] = script
	}
	documented := documentedHealthChecks(t)
	require.ElementsMatch(t, slices.Collect(maps.Keys(scripts)), slices.Collect(maps.Keys(documented)),
		"%s must document one argocd-cm key per health.lua", healthPage)
	for key, script := range scripts {
		t.Run(key, func(t *testing.T) {
			require.Equal(t, strings.TrimSuffix(string(readFile(t, script)), "\n"),
				strings.TrimSuffix(documented[key], "\n"),
				"copy %s into the %s block of %s", script, key, healthPage)
		})
	}
}

// documentedHealthChecks parses the page's yaml blocks that hold health customizations as Argo CD would read them
// from argocd-cm. Each block loses its fence's indentation first, as Markdown renders it.
func documentedHealthChecks(t *testing.T) map[string]string {
	t.Helper()
	checks := map[string]string{}
	inBlock, fence, block := false, "", []string{}
	for _, line := range strings.Split(string(readFile(t, healthPage)), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !inBlock && trimmed == "```yaml":
			inBlock, fence, block = true, strings.TrimSuffix(line, trimmed), block[:0]
		case inBlock && trimmed == "```":
			inBlock = false
			var fragment struct {
				Data map[string]string `json:"data"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(strings.Join(block, "\n")), &fragment))
			for key, value := range fragment.Data {
				if strings.HasPrefix(key, healthKeyPrefix) {
					checks[key] = value
				}
			}
		case inBlock:
			block = append(block, strings.TrimPrefix(line, fence))
		}
	}
	require.NotEmpty(t, checks, "%s has no %s keys in a yaml block", healthPage, healthKeyPrefix)
	return checks
}
