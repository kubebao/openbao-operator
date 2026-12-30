package argocd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

type clusterInput struct {
	obj, spec, status map[string]any
	conditions        map[string]map[string]any
}

func (c clusterInput) degrade(reason string) {
	row := c.conditions["Degraded"]
	row["status"], row["reason"], row["message"] = "True", reason, reason
}

type clusterHealthCase struct {
	name, want string
	edit       func(clusterInput)
}

// Edit a fresh copy for each case. The conditions map refers to the original rows.
func checkClusterHealth(t *testing.T, fixture string, cases []clusterHealthCase) {
	t.Helper()
	dir := filepath.Join(customizationsDir, "kubebao.org", "OpenBaoCluster")
	script := string(readFile(t, filepath.Join(dir, "health.lua")))
	data := readFile(t, filepath.Join(dir, "testdata", fixture))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c clusterInput
			require.NoError(t, yaml.Unmarshal(data, &c.obj))
			c.spec = c.obj["spec"].(map[string]any)
			c.status = c.obj["status"].(map[string]any)
			c.conditions = make(map[string]map[string]any)
			for _, row := range c.status["conditions"].([]any) {
				condition := row.(map[string]any)
				c.conditions[condition["type"].(string)] = condition
			}
			tc.edit(c)
			health, err := runHealthCheck(script, c.obj)
			require.NoError(t, err)
			require.Equal(t, tc.want, health.Status, health.Message)
		})
	}
}

func TestClusterHealthLegacy(t *testing.T) {
	cases := make([]clusterHealthCase, 0, 13)
	cases = append(cases,
		clusterHealthCase{"legacy availability without generation", "Healthy", func(c clusterInput) {
			delete(c.conditions["Available"], "observedGeneration")
		}},
		clusterHealthCase{"reader signals shipped in 0.7.1", "Healthy", func(c clusterInput) {
			c.spec["readReplicas"] = map[string]any{"replicas": 2.0}
			c.status["readReplicas"] = map[string]any{"readyReplicas": 2.0}
			for _, name := range []string{"ReadReplicasReady", "ReadServingAvailable", "ReadReplicaStorageConfigured",
				"RaftMembershipReady", "ReadReplicasAutopilotHealthy"} {
				c.status["conditions"] = append(c.status["conditions"].([]any), map[string]any{
					"type": name, "status": "True", "observedGeneration": 2.0,
				})
			}
		}},
		clusterHealthCase{"failure without observations", "Degraded", func(c clusterInput) {
			c.status["phase"] = "Failed"
			delete(c.status, "conditions")
		}},
		clusterHealthCase{"missing degradation on legacy", "Healthy", func(c clusterInput) {
			c.conditions["Degraded"]["type"] = "Other"
		}},
		clusterHealthCase{"old failure", "Progressing", func(c clusterInput) {
			c.conditions["Degraded"]["observedGeneration"] = 1.0
			c.degrade("UpgradeFailed")
		}},
	)
	// Even an incomplete new report must not inherit the flat legacy readiness.
	for _, name := range []string{"voters", "openbao", "operations"} {
		cases = append(cases, clusterHealthCase{name, "Progressing", func(c clusterInput) {
			c.status[name] = map[string]any{}
		}})
	}
	for _, name := range []string{"VoterTemplateCurrent", "VoterStorageReady",
		readReplicaTemplateCurrent, "ReadReplicaStorageReady", "ReadReplicasRegistered"} {
		cases = append(cases, clusterHealthCase{name, "Progressing", func(c clusterInput) {
			c.status["conditions"] = append(c.status["conditions"].([]any), map[string]any{
				"type": name, "status": "True", "observedGeneration": 1.0,
			})
		}})
	}
	checkClusterHealth(t, "healthy_running.yaml", cases)
}

func TestClusterHealthPriority(t *testing.T) {
	checkClusterHealth(t, "healthy_observed.yaml", []clusterHealthCase{
		{"paused before first observation", "Suspended", func(c clusterInput) {
			c.spec["paused"] = true
			delete(c.obj, "status")
		}},
		{"paused with stale failure", "Suspended", func(c clusterInput) {
			c.spec["paused"] = true
			c.status["observedGeneration"] = 1.0
			c.degrade("UpgradeFailed")
		}},
		{"stale root", "Progressing", func(c clusterInput) {
			c.status["observedGeneration"] = 3.0
			c.degrade("UpgradeFailed")
		}},
		{"failure before availability", "Degraded", func(c clusterInput) {
			c.status["conditions"] = []any{c.conditions["Degraded"]}
			c.degrade("UpgradeFailed")
			delete(c.status, "voters")
		}},
		{"intervention before conditions", "Degraded", func(c clusterInput) {
			delete(c.status, "conditions")
			c.status["breakGlass"] = map[string]any{"active": true, "message": "Repair required"}
		}},
		{"intervention despite warning", "Degraded", func(c clusterInput) {
			c.degrade("RootTokenStored")
			c.status["breakGlass"] = map[string]any{"active": true}
		}},
		{"old failure", "Progressing", func(c clusterInput) {
			c.conditions["Degraded"]["observedGeneration"] = 1.0
			c.degrade("UpgradeFailed")
		}},
		{"future warning", "Progressing", func(c clusterInput) {
			c.conditions["Degraded"]["observedGeneration"] = 3.0
			c.degrade("RootTokenStored")
		}},
		{"warning during backup", "Healthy", func(c clusterInput) {
			c.status["phase"] = "BackingUp"
			c.degrade("RootTokenStored")
		}},
		{"old Failed phase with current health", "Healthy", func(c clusterInput) { c.status["phase"] = "Failed" }},
	})
}

func TestClusterHealthObservedVersion(t *testing.T) {
	checkClusterHealth(t, "healthy_observed.yaml", []clusterHealthCase{
		{"public observations alone", "Healthy", func(c clusterInput) {
			delete(c.status, "phase")
			delete(c.status, "readyReplicas")
			delete(c.status, "currentVersion")
			c.spec["version"] = "v2.7.2"
		}},
		{"stale installed version", "Healthy", func(c clusterInput) {
			c.status["currentVersion"] = "2.7.1"
			c.status["openbao"] = map[string]any{"version": "v2.7.2"}
		}},
		{"mixed or missing versions", "Progressing", func(c clusterInput) { c.status["openbao"] = map[string]any{} }},
		{"resized before upgrade", "Progressing", func(c clusterInput) {
			c.status["openbao"] = map[string]any{"version": "2.7.1"}
		}},
		{"ambiguous version label", "Progressing", func(c clusterInput) {
			c.spec["version"] = "2.7.2+build.1"
			c.status["currentVersion"] = c.spec["version"]
			c.status["openbao"] = map[string]any{"version": "2.7.2-build.1"}
		}},
		{"active preparation before rollout", "Progressing", func(c clusterInput) {
			c.status["operations"] = map[string]any{"upgrade": map[string]any{"active": map[string]any{"stage": "Preparing"}}}
		}},
		{"bound rollout", "Progressing", func(c clusterInput) {
			active := map[string]any{"stage": "UpdatingVoters", "targetVersion": "2.7.2", "voterReplicas": 3.0}
			c.status["operations"] = map[string]any{"upgrade": map[string]any{"active": active}}
		}},
		{"current upgrade condition", "Progressing", func(c clusterInput) {
			c.conditions["Upgrading"]["status"] = "True"
		}},
		{"historical outcome", "Healthy", func(c clusterInput) {
			c.status["operations"] = map[string]any{"upgrade": map[string]any{"last": map[string]any{"outcome": "Failed"}}}
		}},
	})
}

func TestClusterHealthPublishedVoters(t *testing.T) {
	// Pod counts and all conditions still agree with the request.
	checkClusterHealth(t, "healthy_observed.yaml", []clusterHealthCase{
		{"not yet reported", "Healthy", func(c clusterInput) {
			delete(c.status["voters"].(map[string]any), "publishedReplicas")
		}},
		{"fewer", "Progressing", func(c clusterInput) {
			c.status["voters"].(map[string]any)["publishedReplicas"] = 1.0
		}},
		{"more", "Progressing", func(c clusterInput) {
			c.status["voters"].(map[string]any)["publishedReplicas"] = 5.0
		}},
		{"malformed", "Progressing", func(c clusterInput) {
			c.status["voters"].(map[string]any)["publishedReplicas"] = "3"
		}},
	})
}

func TestClusterHealthRequiresCurrentConditions(t *testing.T) {
	for _, name := range []string{"Available", "Degraded", "Upgrading", "VoterStorageReady", "VoterTemplateCurrent",
		readReplicaTemplateCurrent, "ReadReplicasReady", "ReadReplicasRegistered", "ReadReplicaStorageReady",
		"ReadServingAvailable"} {
		t.Run(name, func(t *testing.T) {
			checkClusterHealth(t, "healthy_observed.yaml", []clusterHealthCase{
				{"absent", "Progressing", func(c clusterInput) { c.conditions[name]["type"] = "Other" }},
				{"old", "Progressing", func(c clusterInput) { c.conditions[name]["observedGeneration"] = 1.0 }},
				{"unstamped", "Progressing", func(c clusterInput) { delete(c.conditions[name], "observedGeneration") }},
				{"negative", "Progressing", func(c clusterInput) {
					if name == "Degraded" || name == "Upgrading" {
						c.conditions[name]["status"] = conditionUnknown
					} else {
						c.conditions[name]["status"] = conditionFalse
					}
				}},
			})
		})
	}
}

func TestClusterHealthReaders(t *testing.T) {
	cases := make([]clusterHealthCase, 0, 15)
	cases = append(cases,
		clusterHealthCase{"unobserved", "Progressing", func(c clusterInput) { delete(c.status, "readReplicas") }},
		clusterHealthCase{"ready and registered on the previous template", "Progressing", func(c clusterInput) {
			c.spec["readReplicas"].(map[string]any)["template"] = map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"revision": "next"}},
			}
			c.conditions[readReplicaTemplateCurrent]["status"] = conditionFalse
		}},
		clusterHealthCase{"disabled and drained", "Healthy", func(c clusterInput) {
			c.spec["readReplicas"] = map[string]any{"replicas": 0.0}
			delete(c.status, "readReplicas")
			c.conditions["ReadServingAvailable"]["status"] = conditionFalse
			c.conditions[readReplicaTemplateCurrent]["reason"] = "ReadReplicasDisabled"
		}},
		clusterHealthCase{"draining to zero", "Progressing", func(c clusterInput) {
			c.spec["readReplicas"] = map[string]any{"replicas": 0.0}
			c.conditions[readReplicaTemplateCurrent]["status"] = conditionFalse
		}},
		clusterHealthCase{"draining after removal", "Progressing", func(c clusterInput) {
			delete(c.spec, "readReplicas")
			delete(c.status, "readReplicas")
			c.conditions[readReplicaTemplateCurrent]["status"] = conditionFalse
		}},
		clusterHealthCase{"unconfirmed drain without a count", "Progressing", func(c clusterInput) {
			c.spec["readReplicas"] = map[string]any{}
			delete(c.status, "readReplicas")
			c.conditions[readReplicaTemplateCurrent]["status"] = conditionUnknown
		}},
		clusterHealthCase{"unobserved Autopilot", "Healthy", func(c clusterInput) {
			delete(c.status["readReplicas"].(map[string]any), "healthyReplicas")
			c.conditions["ReadReplicasAutopilotHealthy"]["status"] = conditionUnknown
		}},
		clusterHealthCase{"stale Autopilot", "Healthy", func(c clusterInput) {
			delete(c.status["readReplicas"].(map[string]any), "healthyReplicas")
			c.conditions["ReadReplicasAutopilotHealthy"]["observedGeneration"] = 1.0
			c.conditions["ReadReplicasAutopilotHealthy"]["status"] = conditionFalse
		}},
		clusterHealthCase{"unhealthy Autopilot", "Progressing", func(c clusterInput) {
			c.conditions["ReadReplicasAutopilotHealthy"]["status"] = conditionFalse
		}},
	)
	for _, field := range []string{"desiredReplicas", "readyReplicas", "registeredReplicas", "healthyReplicas"} {
		cases = append(cases, clusterHealthCase{field, "Progressing", func(c clusterInput) {
			c.status["readReplicas"].(map[string]any)[field] = 1.0
		}})
	}
	for _, field := range []string{"readyReplicas", "registeredReplicas"} {
		cases = append(cases, clusterHealthCase{"missing " + field, "Progressing", func(c clusterInput) {
			delete(c.status["readReplicas"].(map[string]any), field)
		}})
	}
	checkClusterHealth(t, "healthy_observed.yaml", cases)
}

func TestClusterHealthIncompleteInput(t *testing.T) {
	checkClusterHealth(t, "healthy_observed.yaml", []clusterHealthCase{
		{"no metadata", "Progressing", func(c clusterInput) { delete(c.obj, "metadata") }},
		{"no spec", "Progressing", func(c clusterInput) { delete(c.obj, "spec") }},
		{"nonpositive generations", "Progressing", func(c clusterInput) {
			c.obj["metadata"] = map[string]any{"generation": -1.0}
			c.status["observedGeneration"] = -1.0
			for _, row := range c.conditions {
				row["observedGeneration"] = -1.0
			}
		}},
		{"invalid count", "Progressing", func(c clusterInput) { c.spec["replicas"] = "3" }},
		{"invalid reader count", "Progressing", func(c clusterInput) {
			c.spec["readReplicas"] = map[string]any{"replicas": -1.0}
		}},
		{"invalid voter report", "Progressing", func(c clusterInput) { c.status["voters"] = true }},
		{"invalid reader report", "Progressing", func(c clusterInput) { c.status["readReplicas"] = "unknown" }},
		{"invalid intervention", "Progressing", func(c clusterInput) {
			c.status["breakGlass"] = map[string]any{"active": "true"}
		}},
		{"invalid operation", "Progressing", func(c clusterInput) { c.status["operations"] = false }},
		{"invalid version", "Progressing", func(c clusterInput) { c.spec["version"] = map[string]any{} }},
		{"invalid condition", "Progressing", func(c clusterInput) { c.status["conditions"] = []any{true} }},
		{"duplicate condition", "Progressing", func(c clusterInput) {
			c.status["conditions"] = append(c.status["conditions"].([]any), c.conditions["Available"])
		}},
	})
}
