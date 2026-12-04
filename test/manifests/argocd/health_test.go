package argocd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/yuin/gopher-lua"
	"sigs.k8s.io/yaml"
)

// customizationsDir uses Argo CD's resource_customizations layout: <group>/<kind>/health.lua beside
// health_test.yaml and testdata/.
const customizationsDir = "../../../config/argocd"

type healthTests struct {
	Tests []struct {
		HealthStatus healthStatus `json:"healthStatus"`
		InputPath    string       `json:"inputPath"`
	} `json:"tests"`
}

type healthStatus struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

func TestHealthChecksMatchFixtures(t *testing.T) {
	for _, script := range healthScripts(t) {
		dir := filepath.Dir(script)
		var suite healthTests
		require.NoError(t, yaml.UnmarshalStrict(readFile(t, filepath.Join(dir, "health_test.yaml")), &suite))
		require.NotEmpty(t, suite.Tests, "%s/health_test.yaml lists no tests", dir)
		for _, test := range suite.Tests {
			input := filepath.Join(dir, test.InputPath)
			name, err := filepath.Rel(customizationsDir, input)
			require.NoError(t, err)
			t.Run(name, func(t *testing.T) {
				var obj map[string]any
				require.NoError(t, yaml.Unmarshal(readFile(t, input), &obj))
				require.Equal(t, test.HealthStatus, runHealthCheck(t, string(readFile(t, script)), obj))
			})
		}
	}
}

func healthScripts(t *testing.T) []string {
	t.Helper()
	scripts, err := filepath.Glob(filepath.Join(customizationsDir, "*", "*", "health.lua"))
	require.NoError(t, err)
	require.NotEmpty(t, scripts, "no health.lua under %s", customizationsDir)
	return scripts
}

// runHealthCheck runs script as Argo CD runs an argocd-cm health customization without useOpenLibs: obj is a
// global, and only the base and table libraries are open, so a script that calls string or math functions fails.
func runHealthCheck(t *testing.T, script string, obj map[string]any) healthStatus {
	t.Helper()
	state := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer state.Close()
	for _, library := range []struct {
		name string
		open lua.LGFunction
	}{{lua.BaseLibName, lua.OpenBase}, {lua.TabLibName, lua.OpenTable}} {
		require.NoError(t, state.CallByParam(lua.P{Fn: state.NewFunction(library.open), Protect: true},
			lua.LString(library.name)))
	}
	state.SetGlobal("obj", toLua(state, obj))
	require.NoError(t, state.DoString(script))
	result, ok := state.Get(-1).(*lua.LTable)
	require.True(t, ok, "health check returned %s, want a table", state.Get(-1).Type())
	return healthStatus{
		Status:  lua.LVAsString(result.RawGetString("status")),
		Message: lua.LVAsString(result.RawGetString("message")),
	}
}

// toLua converts a decoded JSON value the way Argo CD exposes obj: objects become tables keyed by field name,
// and arrays become tables indexed from 1, so ipairs walks them.
func toLua(state *lua.LState, value any) lua.LValue {
	switch typed := value.(type) {
	case bool:
		return lua.LBool(typed)
	case float64:
		return lua.LNumber(typed)
	case string:
		return lua.LString(typed)
	case []any:
		table := state.CreateTable(len(typed), 0)
		for _, item := range typed {
			table.Append(toLua(state, item))
		}
		return table
	case map[string]any:
		table := state.CreateTable(0, len(typed))
		for key, item := range typed {
			table.RawSetString(key, toLua(state, item))
		}
		return table
	default:
		return lua.LNil
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
