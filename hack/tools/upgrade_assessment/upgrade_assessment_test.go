package upgradeassessment

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	clusterUID = "11111111-2222-3333-4444-555555555555"
	otherUID   = "99999999-2222-3333-4444-555555555555"
	canary     = "CANARY-do-not-record"

	crds        = "customresourcedefinitions.apiextensions.k8s.io"
	policies    = "validatingadmissionpolicies.admissionregistration.k8s.io"
	bindings    = "validatingadmissionpolicybindings.admissionregistration.k8s.io"
	deployments = "deployments.apps"
	clusters    = "openbaoclusters.kubebao.org"
	restores    = "openbaorestores.kubebao.org"
	tenants     = "openbaotenants.kubebao.org"
	sets        = "statefulsets.apps"
	claims      = "persistentvolumeclaims"
	jobs        = "jobs.batch"

	// The stub serves lists from files. It has no other behavior, so any call except the expected ones fails the test.
	stub = `#!/bin/sh
printf '%s\n' "$*" >>"$STUB/calls"
[ ! -f "$STUB/stderr" ] || cat "$STUB/stderr" >&2
[ ! -f "$STUB/$5.stderr" ] || cat "$STUB/$5.stderr" >&2
cat "$STUB/$5"
[ ! -f "$STUB/$5.fail" ] || exit 1
`
)

type (
	object       = map[string]any
	list         = []any
	installation map[string]list
)

// healthy returns a 0.7.1 installation with one settled cluster and three voters.
func healthy() installation {
	managed := func(name string) object {
		return object{"namespace": "team", "name": name, "generation": 1,
			"labels":      object{"openbao.org/cluster": "bao", "app.kubernetes.io/managed-by": "openbao-operator"},
			"annotations": object{"openbao.org/owner-uid": clusterUID},
			"ownerReferences": list{object{"apiVersion": "kubebao.org/v1alpha1", "kind": "OpenBaoCluster",
				"name": "bao", "uid": clusterUID, "controller": true}}}
	}
	claim := func(name string) object {
		metadata := managed(name)
		delete(metadata, "ownerReferences")
		return object{"metadata": metadata, "status": object{"phase": "Bound"}}
	}
	i := installation{
		clusters: {object{
			"metadata": object{"namespace": "team", "name": "bao", "uid": clusterUID, "generation": 2},
			"spec":     object{"version": "2.6.5", "replicas": 3, "tls": object{"enabled": true, "mode": "OperatorManaged"}},
			"status": object{"observedGeneration": 2, "initialized": true, "phase": "Running", "currentVersion": "2.6.5",
				"blueGreen": object{"phase": "Idle"}},
		}},
		restores: {}, jobs: {},
		tenants: {object{"metadata": object{"namespace": "openbao-operator-system", "name": "team"},
			"status": object{"provisioned": true}}},
		sets: {object{
			"metadata": managed("bao"),
			"spec":     object{"replicas": 3, "updateStrategy": object{"type": "RollingUpdate"}},
			"status": object{"observedGeneration": 1, "readyReplicas": 3, "updatedReplicas": 3,
				"currentRevision": "bao-1", "updateRevision": "bao-1"},
		}},
		claims: {claim("data-bao-0"), claim("data-bao-1"), claim("data-bao-2")},
	}
	for _, component := range []string{"controller", "provisioner"} {
		i[deployments] = append(i[deployments], object{
			"metadata": object{"name": "openbao-operator-" + component, "generation": 1, "labels": object{
				"app.kubernetes.io/component": component, "app.kubernetes.io/managed-by": "Helm"}},
			"spec": object{"replicas": 1, "template": object{"spec": object{"containers": list{object{
				"name": "manager", "image": "ghcr.io/kubebao/openbao-operator:0.7.1",
				"env": list{object{"name": "OPERATOR_VERSION", "value": "0.7.1"}},
			}}}}},
			"status": object{"observedGeneration": 1, "readyReplicas": 1, "updatedReplicas": 1},
		})
	}
	for _, kind := range []string{"openbaoclusters", "openbaorestores", "openbaotenants"} {
		i[crds] = append(i[crds], object{
			"metadata": object{"name": kind + ".kubebao.org"}, "spec": object{"group": "kubebao.org"},
			"status": object{"storedVersions": list{"v1alpha1"},
				"conditions": list{object{"type": "Established", "status": "True"}}},
		})
	}
	for _, policy := range strings.Fields(`enforce-managed-image-digests lock-controller-statefulset-mutations
		lock-managed-resource-mutations lock-managed-statefulset-scale protect-restore-execution restrict-controller-rbac
		restrict-controller-secret-writes restrict-controller-serviceaccounts restrict-provisioner-namespace-mutations
		restrict-provisioner-rbac restrict-provisioner-tenant-governance restrict-workload-pod-registration
		validate-openbao-tenant validate-openbaocluster validate-openbaorestore`) {
		name := "openbao-operator-openbao-" + policy
		i[policies] = append(i[policies], object{"metadata": object{"name": name}, "spec": object{"failurePolicy": "Fail"}})
		i[bindings] = append(i[bindings], object{"metadata": object{"name": name + "-binding"},
			"spec": object{"policyName": name, "validationActions": list{"Deny"}}})
	}
	return i
}

// at returns the nested object below the first item of a list, creating missing objects.
func (i installation) at(resource string, path ...string) object {
	return within(i[resource][0].(object), path...)
}

func within(o object, path ...string) object {
	for _, key := range path {
		next, ok := o[key].(object)
		if !ok {
			next = object{}
			o[key] = next
		}
		o = next
	}
	return o
}

func manager(deployment any) object {
	return within(deployment.(object), "spec", "template", "spec")["containers"].(list)[0].(object)
}

type fixture struct {
	t                *testing.T
	dir, inventory   string
	collected, calls string
}

// collect runs the collector against the stub. The files replace or add raw stub responses.
func collect(t *testing.T, i installation, files map[string]string, args ...string) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir()}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "kubectl"), []byte(stub), 0o700))
	for resource, items := range i {
		data, err := json.Marshal(object{"kind": "List", "items": items})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(f.dir, resource), data, 0o600))
	}
	for name, text := range files {
		require.NoError(t, os.WriteFile(filepath.Join(f.dir, name), []byte(text), 0o600))
	}
	out := t.TempDir()
	f.inventory = filepath.Join(out, "inventory.jsonl")
	cmd := exec.Command("./upgrade-assessment.sh",
		append([]string{"collect", "--context", "offline", "--output", f.inventory}, args...)...)
	cmd.Env = append(os.Environ(), "STUB="+f.dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	f.collected = string(output)
	calls, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	require.NoError(t, err)
	f.calls = string(calls)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Len(t, entries, 1, "a partial inventory remains")
	return f
}

// assess checks the exit code against the blockers and returns the report.
func (f *fixture) assess() string {
	f.t.Helper()
	output, err := exec.Command("./upgrade-assessment.sh", "assess", f.inventory).CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(f.t, err, &exit, "an assessment must never exit with 0:\n%s", output)
	want := 3
	if strings.Contains(string(output), "[blocker]") {
		want = 2
	}
	require.Equal(f.t, want, exit.ExitCode(), "%s", output)
	require.Contains(f.t, string(output), "[unknown] restarts: all clusters:")
	require.Contains(f.t, string(output), "does not qualify the upgrade")
	return string(output)
}

func (f *fixture) edit(change func(lines []string) []string) {
	f.t.Helper()
	data, err := os.ReadFile(f.inventory)
	require.NoError(f.t, err)
	lines := change(strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"))
	require.NoError(f.t, os.WriteFile(f.inventory, []byte(strings.Join(lines, "\n")), 0o600))
}

// findings returns the lines of a report with the result, except those that every installation gets.
func findings(report string, results ...string) []string {
	var found []string
	for line := range strings.SplitSeq(report, "\n") {
		result, _, ok := strings.Cut(strings.TrimPrefix(line, "["), "]")
		if ok && slices.Contains(results, result) && !strings.Contains(line, "all clusters:") &&
			!strings.Contains(line, "CSI provisioners:") && !strings.Contains(line, "rbac: permissions:") {
			found = append(found, line)
		}
	}
	return found
}

func TestCollectReadsOnlyTheFixedLists(t *testing.T) {
	t.Parallel()
	get := func(resource, args string) string {
		return strings.TrimSpace("--context offline --request-timeout=60s get "+resource+" "+args) + " -o json\n"
	}
	namespaced := func(scope string) string {
		managed := scope + " -l app.kubernetes.io/managed-by=openbao-operator"
		return get(clusters, scope) + get(restores, scope) + get(tenants, scope) +
			get(sets, managed) + get(claims, managed) + get(jobs, managed)
	}
	installed := get(crds, "") + get(policies, "") + get(bindings, "")

	f := collect(t, healthy(), nil)
	require.Equal(t, installed+get(deployments, "-n openbao-operator-system")+namespaced("--all-namespaces"), f.calls)
	info, err := os.Stat(f.inventory)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	f = collect(t, healthy(), nil, "--operator-namespace", "ops", "--namespace", "team", "--namespace", "other")
	require.Equal(t, installed+get(deployments, "-n ops")+namespaced("-n team")+namespaced("-n other"), f.calls)
	report := f.assess()
	require.Contains(t, report, "[unknown] operations: other namespaces: Only these namespaces were read: team, other.")
	require.NotContains(t, report, "[no issue found] operations")

	// This name must not look like a read of all namespaces.
	report = collect(t, healthy(), nil, "--namespace", "all").assess()
	for _, check := range []string{"rbac", "operations", "bootstrap", "ownership", "images", "tls", "storage"} {
		require.Contains(t, report, "[unknown] "+check+": other namespaces: Only these namespaces were read: all.")
		require.NotContains(t, report, "[no issue found] "+check)
	}
}

// Every free-form field of the objects that the collector reads carries the canary.
func TestCollectKeepsNoRawValues(t *testing.T) {
	t.Parallel()
	i := healthy()
	for resource, items := range i {
		for _, item := range items {
			o := item.(object)
			within(o, "metadata", "annotations")["example.com/note"] = canary
			within(o, "metadata", "labels")["example.com/note"] = canary
			within(o, "status")["message"] = canary
			within(o, "status")["conditions"] = append(list{object{"type": canary, "status": canary, "message": canary}},
				func() list { c, _ := o["status"].(object)["conditions"].(list); return c }()...)
			within(o, "spec")["note"] = canary
			if resource == deployments {
				manager(o)["image"] = "registry.example/" + canary + ":" + canary
				manager(o)["env"] = append(manager(o)["env"].(list), object{"name": "OPERATOR_INIT_IMAGE", "value": canary},
					object{"name": canary, "value": canary}, object{"name": "OPENBAO_UNSAFE_ADMISSION_DISABLED", "value": canary})
			}
		}
	}
	spec, status := i.at(clusters, "spec"), i.at(clusters, "status")
	spec["selfInit"] = object{"enabled": true, "requests": list{
		object{"name": canary, "data": object{"password": canary}}}}
	spec["image"], spec["version"] = canary, "2.6.5-"+canary
	spec["audit"] = list{object{"type": "file", "fileOptions": object{"filePath": "/" + canary}}}
	within(spec, "tls")["mode"] = canary
	within(status, "operationLock")["operation"], within(status, "operationLock")["holder"] = canary, canary
	within(status, "upgrade", "failure")["message"] = canary
	status["phase"], within(status, "blueGreen")["phase"] = canary, canary
	i.at(sets, "metadata", "annotations")["openbao.org/owner-uid"] = canary
	i.at(claims, "metadata", "labels")["openbao.org/cluster"] = canary
	i.at(crds, "status")["storedVersions"] = list{canary}
	i[restores] = list{object{"metadata": object{"namespace": "team", "name": "again"},
		"spec": object{"image": canary}, "status": object{"phase": canary, "message": canary}}}
	i[jobs] = list{object{"metadata": object{"namespace": "team", "name": "backup"},
		"spec": object{"template": object{"spec": object{"containers": list{object{"env": list{object{"value": canary}}}}}}}}}

	f := collect(t, i, map[string]string{"stderr": "warning: " + canary + "\n", jobs + ".fail": ""})
	data, err := os.ReadFile(f.inventory)
	require.NoError(t, err)
	report := f.assess()
	for name, text := range map[string]string{"inventory": string(data), "messages": f.collected, "report": report} {
		require.NotContains(t, text, canary, name)
	}
	for _, want := range []string{
		"[unknown] crds: openbaoclusters.kubebao.org:", "[unknown] version: openbao-operator-controller:",
		"[unknown] operations: team/bao: The phase is not known.", "[unknown] operations: team/bao: The operation lock",
		"[unknown] operations: team/bao: The blue-green phase", "[unknown] operations: team/again:",
		"[unknown] operations: jobs (all namespaces): The read did not succeed: failed.", "[unknown] tls: team/bao:",
		"[blocker] ownership: team/bao (statefulset):", "[review] ownership: team/data-bao-0 (claim):",
		"[review] images: openbao-operator-controller: Helper image settings: OPERATOR_INIT_IMAGE.",
		"[review] images: team/bao: Image overrides: spec.image.",
	} {
		require.Contains(t, report, want)
	}
}

func TestInstallationMethods(t *testing.T) {
	t.Parallel()
	const kustomize = "[review] install method: %s: Installed from manifests or Kustomize. " +
		"0.8 has no overlays, so plan the move to a rendered chart."
	manifest := func(i installation) {
		for _, d := range i[deployments] {
			within(d.(object), "metadata", "labels")["app.kubernetes.io/managed-by"] = "kustomize"
		}
	}
	rename := func(i installation, prefix string) {
		for resource, field := range map[string]string{deployments: "metadata", policies: "metadata", bindings: "spec"} {
			key := map[string]string{"metadata": "name", "spec": "policyName"}[field]
			for _, item := range i[resource] {
				o := within(item.(object), field)
				o[key] = strings.Replace(o[key].(string), "openbao-operator-", prefix, 1)
			}
		}
	}
	for name, test := range map[string]struct {
		change func(installation)
		want   []string
	}{
		"Helm": {change: func(installation) {}},
		// A name override changes the name label, which the collector must not depend on.
		"Helm with name overrides": {change: func(i installation) {
			rename(i, "platform-")
			for _, d := range i[deployments] {
				within(d.(object), "metadata", "labels")["app.kubernetes.io/name"] = "acme"
			}
		}},
		"default manifest": {change: manifest, want: []string{
			fmt.Sprintf(kustomize, "openbao-operator-controller"), fmt.Sprintf(kustomize, "openbao-operator-provisioner")}},
		"custom identity": {change: func(i installation) { manifest(i); rename(i, "bank-") }, want: []string{
			fmt.Sprintf(kustomize, "bank-controller"), fmt.Sprintf(kustomize, "bank-provisioner")}},
		"single tenant": {change: func(i installation) {
			manifest(i)
			i[deployments], i[tenants] = i[deployments][:1], list{}
		}, want: []string{fmt.Sprintf(kustomize, "openbao-operator-controller")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			i[deployments] = append(i[deployments], object{"metadata": object{"name": "unrelated"}})
			test.change(i)
			report := collect(t, i, nil).assess()
			require.Equal(t, test.want, findings(report, "blocker", "review", "unknown"), "%s", report)
		})
	}
}

func TestFindings(t *testing.T) {
	t.Parallel()
	status := func(key string, value any) func(installation) {
		return func(i installation) { i.at(clusters, "status")[key] = value }
	}
	spec := func(key string, value any) func(installation) {
		return func(i installation) { i.at(clusters, "spec")[key] = value }
	}
	set := func(section, key string, value any) func(installation) {
		return func(i installation) { i.at(sets, section)[key] = value }
	}
	restore := func(status object) func(installation) {
		return func(i installation) {
			i[restores] = list{object{"metadata": object{"namespace": "team", "name": "again"}, "status": status}}
		}
	}
	release := func(image, version string) func(installation) {
		return func(i installation) {
			for _, d := range i[deployments] {
				manager(d)["image"] = image
				manager(d)["env"] = list{object{"name": "OPERATOR_VERSION", "value": version}}
			}
		}
	}
	for name, test := range map[string]struct {
		change func(installation)
		want   string
	}{
		"missing CRD": {func(i installation) { i[crds] = i[crds][1:] },
			"[blocker] crds: openbaoclusters.kubebao.org: The CRD is missing."},
		"unready CRD": {func(i installation) { i.at(crds, "status")["conditions"] = list{} },
			"[blocker] crds: openbaoclusters.kubebao.org:"},
		"old API group": {func(i installation) {
			i[crds] = append(i[crds], object{"metadata": object{"name": "openbaoclusters.openbao.org"},
				"spec": object{"group": "openbao.org"}})
		}, "[review] crds: openbaoclusters.openbao.org:"},
		"no operator": {func(i installation) { i[deployments] = list{} },
			"[unknown] version: controller: Expected one controller Deployment and found 0."},
		"0.6":   {release("x/y:0.6.3", "0.6.3"), "[blocker] version: openbao-operator-controller: Version 0.6.3."},
		"0.7.0": {release("x/y:0.7.0", "0.7.0"), "[review] version: openbao-operator-controller: Version 0.7.0."},
		"already 0.8": {release("x/y:0.8.0", "0.8.0"),
			"[review] version: openbao-operator-controller: Version 0.8.0 is not"},
		"prerelease": {release("x/y:0.7.1-rc.1", "0.7.1-rc.1"),
			"[review] version: openbao-operator-controller: This is not a stable"},
		"digest only":     {release("x:5000/y@sha256:00", "0.7.1"), "[unknown] version: openbao-operator-controller:"},
		"placeholder":     {release("x/y:0.0.0", "0.0.0"), "[unknown] version: openbao-operator-controller:"},
		"other image tag": {release("x/y:0.7.0", "0.7.1"), "[unknown] version: openbao-operator-controller:"},
		"operator rollout": {func(i installation) { i.at(deployments, "status")["updatedReplicas"] = 0 },
			"[blocker] version: openbao-operator-controller: The Deployment is not fully rolled out"},
		"missing policy": {func(i installation) { i[policies] = i[policies][1:] },
			"[review] admission: openbao-enforce-managed-image-digests:"},
		"audit binding": {func(i installation) { i.at(bindings, "spec")["validationActions"] = list{"Audit"} },
			"[review] admission: openbao-operator-openbao-enforce-managed-image-digests: No binding"},
		"tenant": {func(i installation) { i.at(tenants, "status")["provisioned"] = false },
			"[review] rbac: openbao-operator-system/team:"},
		"stale status": {status("observedGeneration", 1), "[unknown] operations: team/bao: The status does not match"},
		"lock": {status("operationLock", object{"operation": "Backup"}),
			"[blocker] operations: team/bao: A Backup operation"},
		"upgrade": {status("upgrade", object{"completedAt": "2026-01-01T00:00:00Z"}),
			"[blocker] operations: team/bao: status.upgrade is set."},
		"pending version": {status("currentVersion", "2.6.4"),
			"[blocker] operations: team/bao: The current version differs"},
		"blue-green": {status("blueGreen", object{"phase": "Syncing"}),
			"[blocker] operations: team/bao: A blue-green upgrade is in phase Syncing."},
		"break glass": {status("breakGlass", object{"active": true}), "[blocker] operations: team/bao: Break glass"},
		"restore test": {status("backup", object{"restoreTest": object{"active": object{"name": "x"}}}),
			"[blocker] operations: team/bao: A restore test"},
		"retention": {status("backup", object{"retention": object{"active": object{"name": "x"}}}),
			"[blocker] operations: team/bao: Backup retention"},
		"paused": {spec("paused", true), "[review] operations: team/bao: Reconciliation is paused."},
		"running restore": {restore(object{"phase": "Running"}),
			"[blocker] operations: team/again: The restore is in phase Running."},
		"uncertain restore": {restore(object{"phase": "Unknown"}), "[blocker] operations: team/again: The restore outcome"},
		"restore cleanup": {restore(object{"phase": "Failed", "target": object{"cleanup": "Pending"}}),
			"[review] operations: team/again:"},
		"held partition": {set("spec", "updateStrategy",
			object{"type": "RollingUpdate", "rollingUpdate": object{"partition": 3}}),
			"[blocker] operations: team/bao: The rollout is held at partition 3."},
		"voter rollout": {set("status", "updateRevision", "bao-2"),
			"[blocker] operations: team/bao: The rollout is not finished."},
		"unready voter": {set("status", "readyReplicas", 2), "[blocker] operations: team/bao: 2 of 3 replicas are ready."},
		"unfinished Job": {func(i installation) {
			i[jobs] = list{object{"metadata": object{"namespace": "team", "name": "backup"}}}
		}, "[blocker] operations: team/backup:"},
		"bootstrap": {status("initialized", false), "[blocker] bootstrap: team/bao:"},
		"self-init": {spec("selfInit", object{"enabled": true}),
			"[review] bootstrap: team/bao: Self-init is enabled, but"},
		"other owner": {set("metadata", "annotations", object{"openbao.org/owner-uid": otherUID}),
			"[blocker] ownership: team/bao (statefulset):"},
		"owner with another API version": {func(i installation) {
			i.at(sets, "metadata")["ownerReferences"].(list)[0].(object)["apiVersion"] = "kubebao.org/v1beta1"
		}, "[blocker] ownership: team/bao (statefulset): The controller is not this kubebao.org/v1alpha1"},
		"owner of another kind": {func(i installation) {
			i.at(sets, "metadata")["ownerReferences"].(list)[0].(object)["kind"] = "OpenBaoTenant"
		}, "[blocker] ownership: team/bao (statefulset): The controller is not this kubebao.org/v1alpha1"},
		"owner is not the controller": {func(i installation) {
			delete(i.at(sets, "metadata")["ownerReferences"].(list)[0].(object), "controller")
		}, "[blocker] ownership: team/bao (statefulset): The controller reference is missing."},
		"unknown cluster UID": {func(i installation) { delete(i.at(clusters, "metadata"), "uid") },
			"[unknown] ownership: team/bao (statefulset): The cluster UID is not known"},
		"deleted StatefulSet": {set("metadata", "deletionTimestamp", "2026-01-01T00:00:00Z"),
			"[blocker] operations: team/bao: The StatefulSet is being deleted."},
		"deleted Deployment": {func(i installation) {
			i.at(deployments, "metadata")["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}, "[blocker] version: openbao-operator-controller: The Deployment is being deleted."},
		"no annotation": {set("metadata", "annotations", nil),
			"[review] ownership: team/bao (statefulset): The openbao.org/owner-uid"},
		"no controller": {set("metadata", "ownerReferences", list{}),
			"[blocker] ownership: team/bao (statefulset): The controller"},
		"orphaned claim": {func(i installation) {
			i.at(claims, "metadata")["labels"] = object{"openbao.org/cluster": "gone"}
		},
			"[review] ownership: team/data-bao-0 (claim): The cluster label"},
		"external TLS": {spec("tls", object{"enabled": true, "mode": "External"}), "[review] tls: team/bao: Check ca.crt"},
		"missing claim": {func(i installation) { i[claims] = i[claims][:2] },
			"[unknown] storage: team/data-bao-2: The inventory has no claim"},
		"unbound claim": {func(i installation) { i.at(claims, "status")["phase"] = "Pending" },
			"[blocker] storage: team/data-bao-0:"},
		"audit path": {spec("auditFileStorage", object{"mountPath": "/openbao/audit/../data"}),
			"[blocker] storage: team/bao: An audit path"},
		"audit mount": {set("spec", "template", object{"spec": object{"containers": list{object{"volumeMounts": list{
			object{"name": "audit-file-storage", "mountPath": "/var/log"}}}}}}),
			"[blocker] storage: team/bao: The audit mount"},
		"single voter":   {spec("replicas", 1), "[review] restarts: team/bao: The only voter"},
		"scaling":        {spec("replicas", 5), "[blocker] operations: team/bao: The replica count differs"},
		"unknown voters": {spec("replicas", nil), "[unknown] operations: team/bao: The voter count is not known."},
		"no cluster seen": {func(i installation) { i[clusters] = list{} },
			"[unknown] operations: clusters: The inventory has no cluster."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			test.change(i)
			report := collect(t, i, nil).assess()
			require.Contains(t, report, test.want)
			check := strings.Fields(test.want)[1]
			require.NotContains(t, report, "[no issue found] "+check)
		})
	}
}

// One missing ownership record must not hide the other.
func TestOwnershipReportsEachRecord(t *testing.T) {
	t.Parallel()
	const blocked = "[blocker] ownership: team/bao (statefulset): "
	const reviewed = "[review] ownership: team/bao (statefulset): "
	i := healthy()
	delete(i.at(sets, "metadata"), "annotations")
	delete(i.at(sets, "metadata"), "ownerReferences")
	report := collect(t, i, nil).assess()
	require.Contains(t, report, blocked+"The controller reference is missing.")
	require.Contains(t, report, reviewed+"The openbao.org/owner-uid annotation is missing.")

	i = healthy()
	i.at(sets, "metadata", "annotations")["openbao.org/owner-uid"] = otherUID
	i.at(sets, "metadata")["ownerReferences"].(list)[0].(object)["uid"] = otherUID
	report = collect(t, i, nil).assess()
	require.Contains(t, report, blocked+"The controller is not this kubebao.org/v1alpha1 OpenBaoCluster.")
	require.Contains(t, report, blocked+"The openbao.org/owner-uid annotation names a different cluster.")

	// Claims have no controller, so only their annotation is required.
	i = healthy()
	delete(i.at(claims, "metadata"), "annotations")
	report = collect(t, i, nil).assess()
	require.Equal(t, []string{
		"[review] ownership: team/data-bao-0 (claim): The openbao.org/owner-uid annotation is missing.",
	}, findings(report, "blocker", "review", "unknown"), "%s", report)
}

// A read that succeeds but returns no operator proves nothing about the operator.
func TestMissingControllerStaysUnknown(t *testing.T) {
	t.Parallel()
	for found, remaining := range map[string]func(list) list{
		"0": func(list) list { return list{} },
		// Only the provisioner is left.
		"0. Check the operator namespace.": func(all list) list { return all[1:] },
		"2":                                func(all list) list { return append(all, all[0]) },
	} {
		i := healthy()
		i[deployments] = remaining(i[deployments])
		report := collect(t, i, nil).assess()
		for _, check := range []string{"version", "install method", "images"} {
			require.Contains(t, report, "[unknown] "+check+": controller: Expected one controller Deployment and found "+found)
			require.NotContains(t, report, "[no issue found] "+check)
		}
	}
}

// Each generation must be a number, because jq sorts null before every number.
// A status ahead of its object is as inconsistent as one behind it.
func TestUnmatchedGenerationStaysUnknown(t *testing.T) {
	t.Parallel()
	for resource, want := range map[string]string{
		clusters:    "[unknown] operations: team/bao: The status does not match the current generation.",
		sets:        "[unknown] operations: team/bao: The StatefulSet status is not current.",
		deployments: "[unknown] version: openbao-operator-controller: The Deployment status is not current.",
	} {
		for _, field := range []struct{ section, key string }{{"metadata", "generation"}, {"status", "observedGeneration"}} {
			i := healthy()
			delete(i.at(resource, field.section), field.key)
			require.Contains(t, collect(t, i, nil).assess(), want, "%s", field.key)
		}
		i := healthy()
		delete(i.at(resource, "metadata"), "generation")
		delete(i.at(resource, "status"), "observedGeneration")
		require.Contains(t, collect(t, i, nil).assess(), want, "both generations")
		for _, observed := range []int{0, 9} {
			i := healthy()
			i.at(resource, "status")["observedGeneration"] = observed
			require.Contains(t, collect(t, i, nil).assess(), want, "%d", observed)
		}
	}
}

func TestMissingPoolsStayUnknown(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(installation)
		want   string
	}{
		"no StatefulSet": {func(i installation) { i[sets] = list{} },
			"Expected one voter StatefulSet owned by this cluster and found 0."},
		"other owner": {func(i installation) {
			i.at(sets, "metadata")["ownerReferences"].(list)[0].(object)["uid"] = otherUID
		}, "Expected one voter StatefulSet owned by this cluster and found 0."},
		"only the read pool": {func(i installation) { i.at(sets, "metadata")["name"] = "bao-read" },
			"Expected one voter StatefulSet owned by this cluster and found 0."},
		"two voter pools": {func(i installation) { i[sets] = append(i[sets], i[sets][0]) },
			"Expected one voter StatefulSet owned by this cluster and found 2."},
		"no read pool": {func(i installation) { i.at(clusters, "spec")["readReplicas"] = object{"replicas": 2} },
			"Expected one read-replica StatefulSet owned by this cluster and found 0."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			test.change(i)
			report := collect(t, i, nil).assess()
			for _, check := range []string{"operations", "ownership", "storage"} {
				require.Contains(t, report, "[unknown] "+check+": team/bao: "+test.want)
				require.NotContains(t, report, "[no issue found] "+check)
			}
		})
	}
}

// Incomplete evidence must never support "no issue found" or show that an object is missing.
func TestIncompleteEvidenceStaysUnknown(t *testing.T) {
	t.Parallel()
	affected := map[string][]string{
		crds: {"crds"}, policies: {"admission"}, bindings: {"admission"},
		deployments: {"version", "install method", "images"},
		clusters:    {"operations", "bootstrap", "ownership", "images", "tls", "storage"}, restores: {"operations", "images"},
		tenants: {"rbac"}, sets: {"operations", "ownership", "storage"},
		claims: {"ownership", "storage"}, jobs: {"operations"},
	}
	for resource, checks := range affected {
		for name, test := range map[string]struct {
			files map[string]string
			want  string
		}{
			"forbidden": {map[string]string{resource: "", resource + ".fail": "",
				resource + ".stderr": "Error from server (Forbidden): " + canary}, "forbidden"},
			"not served": {map[string]string{resource: "", resource + ".fail": "",
				resource + ".stderr": "error: the server doesn't have a resource type \"" + canary + "\""}, "not served"},
			// The list is valid, but kubectl reports a failure.
			"failed":        {map[string]string{resource + ".fail": ""}, "failed"},
			"empty":         {map[string]string{resource: ""}, "unreadable"},
			"cut short":     {map[string]string{resource: `{"items":[{"metadata":`}, "unreadable"},
			"two documents": {map[string]string{resource: `{"items":[]}{"items":[]}`}, "unreadable"},
			"not a list":    {map[string]string{resource: `{"kind":"Status"}`}, "unreadable"},
		} {
			t.Run(resource+" "+name, func(t *testing.T) {
				t.Parallel()
				f := collect(t, healthy(), test.files)
				require.NotContains(t, f.collected, canary)
				report := f.assess()
				for _, check := range checks {
					require.Regexp(t, `\[unknown\] `+check+`: [a-z]+ \([a-z ]+\): The read did not succeed: `+test.want+`\.`, report)
					require.NotContains(t, report, "[no issue found] "+check+":")
				}
				require.Empty(t, findings(report, "blocker", "review"), "%s", report)
			})
		}
	}
}

// jq can quote a value in its error text when a field has an unexpected type.
func TestUnexpectedTypesStayPrivate(t *testing.T) {
	t.Parallel()
	i := healthy()
	controller := manager(i[deployments][0])
	controller["env"] = append(controller["env"].(list), object{"name": object{"x": canary}})
	f := collect(t, i, nil)
	require.NotContains(t, f.collected, canary)
	report := f.assess()
	require.NotContains(t, report, canary)
	require.Contains(t, report, "[unknown] version: deployments (operator): The read did not succeed: unreadable.")
}

func TestDamagedInventoryStaysUnknown(t *testing.T) {
	t.Parallel()
	age := func(d time.Duration) func([]string) []string {
		return func(lines []string) []string {
			lines[0] = fmt.Sprintf(`{"assessment":1,"started":%d,"namespaces":[]}`, time.Now().Add(d).Unix())
			return lines
		}
	}
	remove := func(part string) func([]string) []string {
		return func(lines []string) []string {
			return slices.DeleteFunc(lines, func(line string) bool { return strings.Contains(line, part) })
		}
	}
	for name, test := range map[string]struct {
		change func([]string) []string
		want   string
	}{
		"empty":     {func([]string) []string { return nil }, "The inventory has no valid header."},
		"no header": {func(l []string) []string { return l[1:] }, "The inventory has no valid header."},
		"cut short": {func(l []string) []string { return l[:len(l)-1] }, "The inventory is cut short."},
		"cut line": {func(l []string) []string { l[len(l)-1] = `{"comp`; return l },
			"The inventory has a malformed line."},
		"other text": {func(l []string) []string { return append([]string{l[0], "notes"}, l[1:]...) },
			"The inventory has a malformed line."},
		"joined twice": {func(l []string) []string { return append(slices.Clone(l), l...) },
			"The read did not succeed: incomplete."},
		"old":           {age(-2 * time.Hour), "The inventory is more than one hour old."},
		"future":        {age(time.Hour), "The collection time is in the future."},
		"missing items": {remove(`"item":`), "The read did not succeed: incomplete."},
		"no results":    {remove(`"result":`), "The read did not succeed: incomplete."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := collect(t, healthy(), nil)
			f.edit(test.change)
			report := f.assess()
			require.Contains(t, report, test.want)
			require.Empty(t, findings(report, "blocker", "review"), "%s", report)
			if name != "missing items" {
				require.NotContains(t, report, "[no issue found]")
			}
		})
	}
}

func TestCollectKeepsAnExistingFile(t *testing.T) {
	t.Parallel()
	output := filepath.Join(t.TempDir(), "inventory.jsonl")
	require.NoError(t, os.WriteFile(output, []byte("keep"), 0o600))
	message, err := exec.Command(
		"./upgrade-assessment.sh", "collect", "--context", "offline", "--output", output,
	).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(message), "already exists")
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}
