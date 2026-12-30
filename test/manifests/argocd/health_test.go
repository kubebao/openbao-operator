package argocd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/yuin/gopher-lua"
	"sigs.k8s.io/yaml"
)

// customizationsDir uses Argo CD's resource_customizations layout: <group>/<kind>/health.lua beside
// health_test.yaml and testdata/.
const customizationsDir = "../../../config/argocd"

// luaTimeout is the execution deadline Argo CD gives each Lua script.
const (
	luaTimeout                 = time.Second
	conditionFalse             = "False"
	conditionUnknown           = "Unknown"
	readReplicaTemplateCurrent = "ReadReplicaTemplateCurrent"
)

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
				health, err := runHealthCheck(string(readFile(t, script)), obj)
				require.NoError(t, err)
				require.Equal(t, test.HealthStatus, health)
			})
		}
	}
}

// An available serving pool can differ from the requested population or template.
// Legacy operators report neither voters nor VoterTemplateCurrent.
func TestServingVotersAndConvergence(t *testing.T) {
	dir := filepath.Join(customizationsDir, "kubebao.org", "OpenBaoCluster")
	script := string(readFile(t, filepath.Join(dir, "health.lua")))
	fixture := readFile(t, filepath.Join(dir, "testdata", "healthy_running.yaml"))
	for _, tc := range []struct {
		name           string
		ready, updated int
		template       string
		reason         string
		generation     int
		want           string
	}{
		{"settled", 3, 3, "True", "", 2, "Healthy"},
		{"waiting for reduction", 5, 5, conditionUnknown, "", 2, "Progressing"},
		{"waiting for expansion", 1, 1, conditionUnknown, "", 2, "Progressing"},
		{"promoted voters retained", 3, 0, conditionFalse, "VoterTemplateRetained", 2, "Suspended"},
		{"stale hold", 3, 0, conditionFalse, "VoterTemplateRetained", 1, "Progressing"},
		{"new resize during hold", 5, 0, conditionFalse, "VoterTemplateRetained", 2, "Progressing"},
		{"same version change", 3, 1, conditionFalse, "", 2, "Progressing"},
		{"unconfirmed template", 3, 3, conditionUnknown, "", 2, "Progressing"},
		{"missing condition", 3, 3, "", "", 2, "Progressing"},
		{"stale template", 3, 3, "True", "", 1, "Progressing"},
		{"conflicting updated count", 3, 1, "True", "", 2, "Progressing"},
		{"conflicting ready count", 5, 3, "True", "", 2, "Progressing"},
		{"missing ready count despite legacy readiness", -1, 3, "True", "", 2, "Progressing"},
		{"missing updated count", 3, -1, "True", "", 2, "Progressing"},
		{"only server observations", -1, -1, "", "", 2, "Progressing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]any
			require.NoError(t, yaml.Unmarshal(fixture, &obj))
			status, ok := obj["status"].(map[string]any)
			require.True(t, ok)
			status["openbao"] = map[string]any{"version": "2.7.2"}
			conditions, ok := status["conditions"].([]any)
			require.True(t, ok)
			conditions = append(conditions, map[string]any{
				"type": "VoterStorageReady", "status": "True", "observedGeneration": float64(2),
			}, map[string]any{
				"type": readReplicaTemplateCurrent, "status": "True", "observedGeneration": float64(2),
				"reason": "ReadReplicasDisabled",
			}, map[string]any{
				"type": "Upgrading", "status": conditionFalse, "observedGeneration": float64(2),
			})
			voters := map[string]any{}
			if tc.ready >= 0 {
				voters["readyReplicas"] = float64(tc.ready)
			}
			if tc.updated >= 0 {
				voters["updatedReplicas"] = float64(tc.updated)
			}
			if len(voters) > 0 {
				status["voters"] = voters
			}
			if tc.template != "" {
				conditions = append(conditions, map[string]any{
					"type": "VoterTemplateCurrent", "status": tc.template, "reason": tc.reason,
					"observedGeneration": float64(tc.generation),
				})
			}
			status["conditions"] = conditions
			health, err := runHealthCheck(script, obj)
			require.NoError(t, err)
			require.Equal(t, tc.want, health.Status, health.Message)
		})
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
// global, only the base and table libraries are open, so a script that calls string or math functions fails, and the
// script has one second to finish.
func runHealthCheck(script string, obj map[string]any) (healthStatus, error) {
	state := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer state.Close()
	ctx, cancel := context.WithTimeout(context.Background(), luaTimeout)
	defer cancel()
	state.SetContext(ctx)
	for _, library := range []struct {
		name string
		open lua.LGFunction
	}{{lua.BaseLibName, lua.OpenBase}, {lua.TabLibName, lua.OpenTable}} {
		if err := state.CallByParam(lua.P{Fn: state.NewFunction(library.open), Protect: true},
			lua.LString(library.name)); err != nil {
			return healthStatus{}, err
		}
	}
	state.SetGlobal("obj", toLua(state, obj))
	if err := state.DoString(script); err != nil {
		return healthStatus{}, err
	}
	result, ok := state.Get(-1).(*lua.LTable)
	if !ok {
		return healthStatus{}, fmt.Errorf("health check returned %s, want a table", state.Get(-1).Type())
	}
	return decodeHealthStatus(result)
}

// decodeHealthStatus reads the returned table as Argo CD does. Argo CD encodes the table as JSON and decodes status and
// message as strings, so a table with a non-string key, a status that is not a string, or a message that is neither a
// string nor absent fails there instead of being converted.
func decodeHealthStatus(table *lua.LTable) (healthStatus, error) {
	var err error
	table.ForEach(func(key, _ lua.LValue) {
		if err == nil && key.Type() != lua.LTString {
			err = fmt.Errorf("health check returned a table with %s key %s, want only string keys", key.Type(), key)
		}
	})
	if err != nil {
		return healthStatus{}, err
	}
	status, ok := table.RawGetString("status").(lua.LString)
	if !ok {
		return healthStatus{}, fmt.Errorf("health check returned a %s status, want a string",
			table.RawGetString("status").Type())
	}
	message := table.RawGetString("message")
	if message.Type() != lua.LTString && message.Type() != lua.LTNil {
		return healthStatus{}, fmt.Errorf("health check returned a %s message, want a string or none", message.Type())
	}
	return healthStatus{Status: string(status), Message: lua.LVAsString(message)}, nil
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
