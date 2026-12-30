package upgradeassessment

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	readPool    = "bao-read" // The operator fixes this name.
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

// rename gives the operator and its policies another name prefix, as a chart or Kustomize would.
func rename(i installation, prefix string) {
	replace := func(o object, key string) {
		o[key] = strings.Replace(o[key].(string), "openbao-operator-", prefix, 1)
	}
	for _, resource := range []string{deployments, policies, bindings} {
		for _, item := range i[resource] {
			replace(within(item.(object), "metadata"), "name")
			if resource == bindings {
				replace(within(item.(object), "spec"), "policyName")
			}
			if resource == deployments {
				setEnv(item, "OPERATOR_SERVICE_ACCOUNT_NAME", prefix+"controller")
			}
		}
	}
}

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
				"acceptedUpgradeStrategy": "RollingUpdate", "blueGreen": object{"phase": "Idle"}},
		}},
		restores: {}, jobs: {},
		tenants: {object{"metadata": object{"namespace": "openbao-operator-system", "name": "team"},
			"status": object{"provisioned": true}}},
		sets: {object{
			"metadata": managed("bao"),
			"spec":     object{"replicas": 3, "updateStrategy": object{"type": "RollingUpdate"}},
			"status": object{"observedGeneration": 1, "replicas": 3, "readyReplicas": 3, "updatedReplicas": 3,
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
				"env": list{object{"name": "OPERATOR_VERSION", "value": "0.7.1"},
					object{"name": "OPERATOR_NAME_PREFIX", "value": "openbao-operator-"},
					object{"name": "OPERATOR_SERVICE_ACCOUNT_NAME", "value": "openbao-operator-controller"}},
			}}}}},
			"status": object{"observedGeneration": 1, "replicas": 1, "readyReplicas": 1, "updatedReplicas": 1},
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

// setEnv replaces or adds one variable of the manager. A nil value removes it.
func setEnv(deployment any, name string, value any) {
	env := slices.DeleteFunc(slices.Clone(manager(deployment)["env"].(list)), func(item any) bool {
		return item.(object)["name"] == name
	})
	if value != nil {
		env = append(env, object{"name": name, "value": value})
	}
	manager(deployment)["env"] = env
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

// item changes the first record of a list that contains the text. It fails if there is none.
func (f *fixture) item(read, text string, change func(item object)) {
	f.t.Helper()
	f.edit(func(lines []string) []string {
		for n, line := range lines {
			var record object
			if json.Unmarshal([]byte(line), &record) != nil || record["read"] != read || record["item"] == nil ||
				!strings.Contains(line, text) {
				continue
			}
			change(record["item"].(object))
			data, err := json.Marshal(record)
			require.NoError(f.t, err)
			lines[n] = string(data)
			return lines
		}
		require.Fail(f.t, "no such record", "%s %s", read, text)
		return lines
	})
}

// ignoreFailures makes the first policy wrong.
func ignoreFailures(i installation) { i.at(policies, "spec")["failurePolicy"] = "Ignore" }

// missing removes a field instead of changing its value.
const missing = "remove this field"

func change(field string, value any) func(object) {
	return func(item object) {
		item[field] = value
		if value == missing {
			delete(item, field)
		}
	}
}

// findings returns the lines of a report with the result, except those that every installation gets.
func findings(report string, results ...string) []string {
	var found []string
	for line := range strings.SplitSeq(report, "\n") {
		result, _, ok := strings.Cut(strings.TrimPrefix(line, "["), "]")
		if ok && slices.Contains(results, result) && !strings.Contains(line, "all clusters:") &&
			!strings.Contains(line, "CSI provisioners:") && !strings.Contains(line, "rbac: permissions:") &&
			!strings.Contains(line, "admission: policy contents:") {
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
					object{"name": canary, "value": canary}, object{"name": unsafeAdmission, "value": canary})
			}
		}
	}
	spec, status := i.at(clusters, "spec"), i.at(clusters, "status")
	spec["selfInit"] = object{"enabled": true, "requests": list{
		object{"name": canary, "data": object{"password": canary}}}}
	spec["image"], spec["version"] = canary, "2.6.5-"+canary
	spec["audit"] = list{object{"type": "file", "fileOptions": object{"filePath": "/" + canary}}}
	spec["auditFileStorage"] = object{"mountPath": "/openbao/audit/" + canary}
	spec["audit"] = append(spec["audit"].(list),
		object{"type": "file", "options": object{"file_path": "/openbao/audit/" + canary + "/log", "mode": canary}})
	spec["selfInit"].(object)["requests"] = append(spec["selfInit"].(object)["requests"].(list),
		object{"path": "sys/audit/" + canary,
			"auditDevice": object{"type": "file", "fileOptions": object{"filePath": canary}}})
	within(spec, "backup", "restoreTest", "clusterTemplate")["image"] = canary
	mapping := list{object{"name": canary, "secretKey": canary}}
	spec["unseal"] = object{"type": "pkcs11", "credentialsSecretRef": object{"name": canary},
		"pkcs11": object{"lib": canary, "pin": canary, "runtime": object{"env": mapping, "fileEnv": mapping}}}
	i.at(sets, "spec", "template", "spec")["containers"] = list{object{"name": "bao",
		"env":          list{object{"name": "PATH", "value": canary}},
		"volumeMounts": list{object{"name": "audit-file-storage", "mountPath": "/" + canary}}}}
	setEnv(i[deployments][0], "OPERATOR_NAME_PREFIX", canary)
	i.at(bindings, "spec")["policyName"] = canary
	within(spec, "tls")["mode"] = canary
	within(status, "operationLock")["operation"], within(status, "operationLock")["holder"] = canary, canary
	within(status, "upgrade", "failure")["message"] = canary
	status["phase"], within(status, "blueGreen")["phase"] = canary, canary
	i.at(sets, "metadata", "annotations")["openbao.org/owner-uid"] = canary
	i.at(claims, "metadata", "labels")["openbao.org/cluster"] = canary
	i.at(crds, "status")["storedVersions"] = list{canary}
	i[restores] = list{object{"metadata": object{"namespace": "team", "name": "again"},
		"spec":   object{"image": canary, "clusterTemplate": object{"initContainer": object{"image": canary}}},
		"status": object{"phase": canary, "message": canary, "administratorDisposition": canary}}}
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
		"[review] images: team/bao: Image overrides: spec.image, spec.backup.restoreTest.clusterTemplate.image.",
		"[review] images: team/again: Image overrides: spec.image, spec.clusterTemplate.initContainer.image.",
		"[unknown] admission: openbao-operator-controller: The policy name prefix is not known",
		"[blocker] storage: team/bao: An audit file path is outside",
		"[blocker] storage: team/bao: The audit mount is outside",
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
			setEnv(d, "OPERATOR_NAME_PREFIX", nil) // Only the chart sets the prefix.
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
				setEnv(d, "OPERATOR_NAME_PREFIX", "platform")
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
			test.change(i)
			i[deployments] = append(i[deployments], object{"metadata": object{"name": "unrelated"}})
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
				setEnv(d, "OPERATOR_VERSION", version)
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
			"[review] admission: openbao-operator-openbao-enforce-managed-image-digests: The 0.7.1 admission policy"},
		"audit binding": {func(i installation) { i.at(bindings, "spec")["validationActions"] = list{"Audit"} },
			"[review] admission: openbao-operator-openbao-enforce-managed-image-digests: The binding does not deny"},
		"tenant": {func(i installation) { i.at(tenants, "status")["provisioned"] = false },
			"[review] rbac: openbao-operator-system/team:"},
		"stale status": {status("observedGeneration", 1), "[unknown] operations: team/bao: The status does not match"},
		"lock": {status("operationLock", object{"operation": "Backup"}),
			"[blocker] operations: team/bao: A Backup operation"},
		"upgrade": {status("upgrade", object{"completedAt": "2026-01-01T00:00:00Z"}),
			"[blocker] operations: team/bao: status.upgrade is set."},
		"pending version": {status("currentVersion", "2.6.4"),
			"[blocker] operations: team/bao: The current version differs"},
		"old strategy": {spec("upgrade", object{"strategy": "BlueGreen"}),
			"[blocker] operations: team/bao: Switch to RollingUpdate"},
		"unverified switch": {status("acceptedUpgradeStrategy", "BlueGreen"),
			"[blocker] operations: team/bao: Switch to RollingUpdate"},
		"unacknowledged pool": {status("acceptedUpgradeStrategy", nil),
			"[blocker] operations: team/bao: Switch to RollingUpdate"},
		"retired configuration": {spec("upgrade", object{"blueGreen": object{}}), "[blocker] operations: team/bao: Remove"},
		"promotion token": {spec("upgrade", object{"requests": object{"promote": canary}}),
			"[blocker] operations: team/bao: Remove"},
		"withdrawn request": {status("blueGreen", object{"phase": "Idle", "greenRevision": canary}),
			"[blocker] operations: team/bao: Complete"},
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
		"retained voter hold": {func(i installation) {
			annotations := within(i.at(sets, "metadata"), "annotations")
			annotations["openbao.org/voter-rollout-template"] = "deferred:" + strings.Repeat("a", 64)
			i.at(sets, "spec")["updateStrategy"] = object{"type": "RollingUpdate", "rollingUpdate": object{"partition": 3}}
			counts := i.at(sets, "status")
			counts["updatedReplicas"], counts["currentReplicas"], counts["updateRevision"] = 0, 3, "bao-2"
		}, "[review] operations: team/bao: Verify the retained voters"},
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
			"[blocker] storage: team/bao: The audit mount"},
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
		"only the read pool": {func(i installation) { i.at(sets, "metadata")["name"] = readPool },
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
			lines[0] = fmt.Sprintf(`{"assessment":5,"started":%d,"namespaces":[]}`, time.Now().Add(d).Unix())
			return lines
		}
	}
	format := func(version int) func([]string) []string {
		return func(lines []string) []string {
			lines[0] = strings.Replace(lines[0], `"assessment":5`, fmt.Sprintf(`"assessment":%d`, version), 1)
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
		"unknown read": {func(l []string) []string {
			return slices.Insert(l, 1, `{"read":"jobs","scope":"other","item":{"finished":false}}`)
		}, "The inventory has a malformed line."},
		"format 1": {format(1), "An earlier version of this script created the inventory. Collect it again."},
		"format 2": {format(2), "An earlier version of this script created the inventory. Collect it again."},
		"format 3": {format(3), "An earlier version of this script created the inventory. Collect it again."},
		"format 4": {format(4), "An earlier version of this script created the inventory. Collect it again."},
		"format 6": {format(6), "The inventory has no valid header."},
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

// A damaged record must not count as an object, or a check would miss what it described.
func TestDamagedRecordsStayUnknown(t *testing.T) {
	t.Parallel()
	const job = `"read":"jobs","scope":"*"`
	for name, change := range map[string]func(line string) string{
		"text":          func(string) string { return `{` + job + `,"item":"backup"}` },
		"number":        func(string) string { return `{` + job + `,"item":1}` },
		"list":          func(string) string { return `{` + job + `,"item":[{"finished":true}]}` },
		"true":          func(string) string { return `{` + job + `,"item":true}` },
		"false":         func(string) string { return `{` + job + `,"item":false}` },
		"null":          func(string) string { return `{` + job + `,"item":null}` },
		"no item":       func(string) string { return `{` + job + `}` },
		"other key":     func(line string) string { return strings.Replace(line, `"item"`, `"items"`, 1) },
		"count as text": func(line string) string { return strings.Replace(line, `"count":1`, `"count":"1"`, 1) },
		"count too low": func(line string) string { return strings.Replace(line, `"count":1`, `"count":0`, 1) },
		"second count": func(line string) string {
			return strings.Replace(line, `"count":1}`, `"count":1}`+"\n{"+job+`,"count":0}`, 1)
		},
		"second result": func(line string) string {
			return strings.Replace(line, `"result":"ok"}`, `"result":"ok"}`+"\n{"+job+`,"result":null}`, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			i[jobs] = list{object{"metadata": object{"namespace": "team", "name": "backup"}}}
			f := collect(t, i, nil)
			require.Contains(t, f.assess(), "[blocker] operations: team/backup: The Job is not finished.")
			f.edit(func(lines []string) []string {
				for n, line := range lines {
					countOrResult := strings.Contains(name, "count") || strings.Contains(name, "result")
					if strings.Contains(line, job) && strings.Contains(line, `"item"`) != countOrResult {
						lines[n] = change(line)
					}
				}
				return lines
			})
			report := f.assess()
			require.Contains(t, report, "[unknown] operations: jobs (all namespaces): The read did not succeed: incomplete.")
			require.NotContains(t, report, "[no issue found] operations")
		})
	}

	// The API never returns such an item, so the collector must not skip it.
	i := healthy()
	i[jobs] = list{nil}
	require.Contains(t, collect(t, i, nil).assess(),
		"[unknown] operations: jobs (all namespaces): The read did not succeed: unreadable.")
}

// everyList adds a restore and a Job, so that each list has a record.
func everyList() installation {
	i := healthy()
	i[restores] = list{object{"metadata": object{"namespace": "team", "name": "again"},
		"status": object{"phase": "Completed", "target": object{"cleanup": "Complete"}}}}
	i[jobs] = list{object{"metadata": object{"namespace": "team", "name": "backup"},
		"status": object{"conditions": list{object{"type": "Complete", "status": "True"}}}}}
	return i
}

// Damage one field in the first record of every list at once. No check can use the lost value or report a clean result.
func TestInvalidFieldsStayUnknown(t *testing.T) {
	t.Parallel()
	source := collect(t, everyList(), nil)
	require.Empty(t, findings(source.assess(), "blocker", "review", "unknown"))
	data, err := os.ReadFile(source.inventory)
	require.NoError(t, err)
	fields := map[string][]string{}
	most := 0
	for line := range strings.Lines(string(data)) {
		var record struct {
			Read string
			Item object
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record.Item != nil && fields[record.Read] == nil {
			fields[record.Read] = slices.Sorted(maps.Keys(record.Item))
			most = max(most, len(record.Item))
		}
	}
	require.Len(t, fields, 10)
	for n := range most {
		for name, value := range map[string]any{
			"missing": missing, "object": object{}, "list": list{7}, "true text": "true",
		} {
			t.Run(fmt.Sprintf("field %d %s", n, name), func(t *testing.T) {
				t.Parallel()
				f := &fixture{t: t, inventory: filepath.Join(t.TempDir(), "inventory.jsonl")}
				require.NoError(t, os.WriteFile(f.inventory, data, 0o600))
				damaged := map[string]string{}
				for read, names := range fields {
					// Any text is a valid name or version. Those values cannot be checked without the cluster.
					text := []string{"name", "namespace", "uid", "policyName", "version", "imageVersion", "cluster"}
					if n < len(names) && (name != "true text" || !slices.Contains(text, names[n])) {
						f.item(read, "", change(names[n], value))
						damaged[read] = names[n]
					}
				}
				report := f.assess()
				require.Empty(t, findings(report, "blocker", "review"), "%v\n%s", damaged, report)
				for read, field := range damaged {
					require.Regexp(t, `\[unknown\] [a-z ]+: `+read+` \([a-z ]+\): The read did not succeed: incomplete\.`,
						report, field)
				}
			})
		}
	}
}

// Every value that the projection keeps must be valid in the assessment.
func TestAssessmentAcceptsEveryKnownValue(t *testing.T) {
	t.Parallel()
	projection, err := os.ReadFile("project.jq")
	require.NoError(t, err)
	assessment, err := os.ReadFile("assess.jq")
	require.NoError(t, err)
	compact := strings.Join(strings.Fields(string(assessment)), "")
	lists := regexp.MustCompile(`(?s)known\((\[".*?\])\)`).FindAllStringSubmatch(string(projection), -1)
	require.Greater(t, len(lists), 10)
	for _, values := range lists {
		if values[1] != `["v1alpha1"]` { // The assessment reports other stored versions as unknown.
			require.Contains(t, compact, "known("+strings.Join(strings.Fields(values[1]), "")+")")
		}
	}
}

// A damaged record must not hide what the other records show.
func TestValidRecordsRemain(t *testing.T) {
	t.Parallel()
	job := func(name string) object { return object{"metadata": object{"namespace": "team", "name": name}} }
	for name, value := range map[string]any{
		"text": "false", "number": 0, "missing": missing, "null": nil, "list": list{}, "object": object{},
	} {
		t.Run("Job finished "+name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			i[jobs] = list{job("damaged"), job("backup")}
			f := collect(t, i, nil)
			f.item("jobs", "damaged", change("finished", value))
			require.Equal(t, []string{
				"[blocker] operations: team/backup: The Job is not finished.",
				"[unknown] operations: jobs (all namespaces): The read did not succeed: incomplete.",
			}, findings(f.assess(), "blocker", "review", "unknown"))
		})
	}

	// The other fields of the same record, and records of other lists, also remain.
	i := healthy()
	i.at(clusters, "status")["phase"] = "Upgrading"
	i.at(claims, "metadata", "annotations")["openbao.org/owner-uid"] = otherUID
	i.at(crds, "status")["conditions"] = list{}
	f := collect(t, i, nil)
	f.item("clusters", "", change("paused", "false"))
	f.item("claims", "data-bao-1", change("deleting", 0))
	f.item("crds", "openbaotenants", change("stored", missing))
	require.Equal(t, []string{
		"[blocker] crds: openbaoclusters.kubebao.org: The CRD is not established.",
		"[blocker] operations: team/bao: The cluster phase is Upgrading.",
		"[blocker] ownership: team/data-bao-0 (claim): The openbao.org/owner-uid annotation names a different cluster.",
	}, findings(f.assess(), "blocker", "review"))
}

// A denied read in one namespace must not hide what another namespace shows.
func TestOtherNamespacesRemain(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(installation)
		want   string
	}{
		"StatefulSet UID": {func(i installation) {
			i.at(sets, "metadata", "annotations")["openbao.org/owner-uid"] = otherUID
		}, "[blocker] ownership: team/bao (statefulset): The openbao.org/owner-uid annotation names a different cluster."},
		"controller UID": {func(i installation) {
			i.at(sets, "metadata")["ownerReferences"].(list)[0].(object)["uid"] = otherUID
		}, "[blocker] ownership: team/bao (statefulset): The controller is not this kubebao.org/v1alpha1 OpenBaoCluster."},
		"no controller": {func(i installation) { delete(i.at(sets, "metadata"), "ownerReferences") },
			"[blocker] ownership: team/bao (statefulset): The controller reference is missing."},
		"claim UID": {func(i installation) {
			i.at(claims, "metadata", "annotations")["openbao.org/owner-uid"] = otherUID
		}, "[blocker] ownership: team/data-bao-0 (claim): The openbao.org/owner-uid annotation names a different cluster."},
		"unknown cluster": {func(i installation) {
			i.at(claims, "metadata", "labels")["openbao.org/cluster"] = "gone"
		}, "[review] ownership: team/data-bao-0 (claim): The cluster label matches no cluster in this inventory."},
		"no voters": {func(i installation) { i[sets] = list{} },
			"[unknown] ownership: team/bao: Expected one voter StatefulSet owned by this cluster and found 0."},
		"missing claim": {func(i installation) { i[claims] = i[claims][:2] },
			"[unknown] storage: team/data-bao-2: The inventory has no claim with this name for bao."},
	} {
		for _, order := range [][]string{{"team", "other"}, {"other", "team"}} {
			t.Run(name+" "+order[0]+" first", func(t *testing.T) {
				t.Parallel()
				i := healthy()
				test.change(i)
				f := collect(t, i, nil, "--namespace", order[0], "--namespace", order[1])
				// The stub returns the same lists for every namespace. In the other one, every read is denied.
				f.edit(func(lines []string) []string {
					lines = slices.DeleteFunc(lines, func(line string) bool {
						return strings.Contains(line, `"scope":"other"`) && !strings.Contains(line, `"result"`)
					})
					for n := range lines {
						if strings.Contains(lines[n], `"scope":"other"`) {
							lines[n] = strings.Replace(lines[n], `"result":"ok"`, `"result":"forbidden"`, 1)
						}
					}
					return lines
				})
				report := f.assess()
				require.Contains(t, report, test.want)
				require.Contains(t, report, "[unknown] ownership: clusters (other): The read did not succeed: forbidden.")
			})
		}
	}

	// Without the clusters of a namespace, its objects can still belong to one of them.
	i := healthy()
	f := collect(t, i, map[string]string{clusters: "", clusters + ".fail": ""}, "--namespace", "team")
	require.Empty(t, findings(f.assess(), "blocker", "review"))
}

func TestAdmissionChecksTheSelectedInstallation(t *testing.T) {
	t.Parallel()
	const policy = "openbao-enforce-managed-image-digests"
	// other adds the first policy of another installation, with a binding that enforces it or not.
	other := func(prefix, action string) func(installation) {
		return func(i installation) {
			i[policies] = append(i[policies], object{"metadata": object{"name": prefix + policy},
				"spec": object{"failurePolicy": "Fail"}})
			i[bindings] = append(i[bindings], object{"metadata": object{"name": prefix + policy + "-binding"},
				"spec": object{"policyName": prefix + policy, "validationActions": list{action}}})
		}
	}
	env := func(name string, value any) func(installation) {
		return func(i installation) {
			for _, d := range i[deployments] {
				setEnv(d, name, value)
			}
		}
	}
	unprefixed := func(i installation) {
		rename(i, "")
		env("OPERATOR_NAME_PREFIX", nil)(i)
	}
	const expected = "[review] admission: openbao-operator-" + policy + ": "
	const missing = "The binding openbao-operator-" + policy + "-binding is missing."
	unknown := make([]string, 0, 2)
	for _, component := range []string{"controller", "provisioner"} {
		unknown = append(unknown, "[unknown] admission: openbao-operator-"+component+
			": The policy name prefix is not known, so its policies cannot be matched.")
	}
	for name, test := range map[string]struct {
		changes []func(installation)
		want    []string
	}{
		"other installation": {[]func(installation){other("bank-", "Deny")}, nil},
		// Another installation must not cause a finding either.
		"other installation without Deny": {[]func(installation){other("bank-", "Audit")}, nil},
		"policy only in the other installation": {[]func(installation){other("bank-", "Deny"),
			func(i installation) { i[policies], i[bindings] = i[policies][1:], i[bindings][1:] }},
			[]string{expected + "The 0.7.1 admission policy is missing."}},
		"default policies do not replace a selected prefix": {[]func(installation){env("OPERATOR_NAME_PREFIX", "bank-"),
			func(i installation) { i[policies], i[bindings] = i[policies][:1], i[bindings][:1] }}, nil},
		"no binding": {[]func(installation){func(i installation) { i[bindings] = i[bindings][1:] }},
			[]string{expected + missing}},
		"binding with another name": {[]func(installation){
			func(i installation) { i.at(bindings, "metadata")["name"] = "mine" }}, []string{expected + missing}},
		"binding of another policy": {[]func(installation){other("bank-", "Deny"),
			func(i installation) { i.at(bindings, "spec")["policyName"] = "bank-" + policy }},
			[]string{expected + "The binding names another policy."}},
		"failure policy": {[]func(installation){ignoreFailures},
			[]string{expected + "The failure policy is not Fail."}},
		"prefix with spaces and no dash": {[]func(installation){env("OPERATOR_NAME_PREFIX", " openbao-operator ")}, nil},
		"prefix from the ServiceAccount": {[]func(installation){env("OPERATOR_NAME_PREFIX", nil)}, nil},
		"other prefix from the ServiceAccount": {[]func(installation){func(i installation) { rename(i, "bank-") },
			env("OPERATOR_NAME_PREFIX", nil), env("OPERATOR_SERVICE_ACCOUNT_NAME", " bank-controller ")}, nil},
		"empty prefix": {[]func(installation){env("OPERATOR_NAME_PREFIX", " ")}, nil},
		"default prefix": {[]func(installation){env("OPERATOR_NAME_PREFIX", nil),
			env("OPERATOR_SERVICE_ACCOUNT_NAME", "custom")}, nil},
		"no prefix": {[]func(installation){unprefixed, env("OPERATOR_SERVICE_ACCOUNT_NAME", nil)}, nil},
		"no prefix in the ServiceAccount": {[]func(installation){unprefixed,
			env("OPERATOR_SERVICE_ACCOUNT_NAME", "controller"), other("openbao-operator-", "Audit")}, nil},
		// The manager reads the binding of the first prefix that has one.
		"default prefix comes first": {[]func(installation){unprefixed, env("OPERATOR_SERVICE_ACCOUNT_NAME", nil),
			other("openbao-operator-", "Audit")}, []string{expected + "The binding does not deny requests."}},
		// It looks for each binding separately, and a correct binding without a prefix does not replace a wrong one.
		"default prefix for one policy": {[]func(installation){unprefixed, env("OPERATOR_SERVICE_ACCOUNT_NAME", nil),
			other("openbao-operator-", "Deny")}, nil},
		"default prefix names the other policy": {[]func(installation){unprefixed,
			env("OPERATOR_SERVICE_ACCOUNT_NAME", nil), other("openbao-operator-", "Deny"), func(i installation) {
				i[bindings][len(i[bindings])-1].(object)["spec"].(object)["policyName"] = policy
			}}, []string{expected + "The binding names another policy."}},
		"policy without a binding does not count": {[]func(installation){unprefixed,
			env("OPERATOR_SERVICE_ACCOUNT_NAME", nil), other("openbao-operator-", "Deny"),
			func(i installation) { i[bindings] = i[bindings][:len(i[bindings])-1] }}, nil},
		"prefix from another object": {[]func(installation){func(i installation) {
			for _, d := range i[deployments] {
				setEnv(d, "OPERATOR_NAME_PREFIX", nil)
				manager(d)["env"] = append(manager(d)["env"].(list), object{"name": "OPERATOR_NAME_PREFIX",
					"valueFrom": object{"configMapKeyRef": object{"name": canary, "key": canary}}})
			}
		}}, unknown},
		"prefix can come from envFrom": {[]func(installation){env("OPERATOR_NAME_PREFIX", nil), func(i installation) {
			for _, d := range i[deployments] {
				setEnv(d, unsafeAdmission, "")
				manager(d)["envFrom"] = list{object{"configMapRef": object{"name": canary}}}
			}
		}}, unknown},
		"ServiceAccount with a reference": {[]func(installation){env("OPERATOR_NAME_PREFIX", nil),
			env("OPERATOR_SERVICE_ACCOUNT_NAME", "$(NAME)")}, unknown},
		"prefix with a reference": {[]func(installation){env("OPERATOR_NAME_PREFIX", "$(POD_NAMESPACE)-")}, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			for _, change := range test.changes {
				change(i)
			}
			report := collect(t, i, nil).assess()
			if name == "default policies do not replace a selected prefix" {
				require.Len(t, findings(report, "review"), 15, "%s", report)
				require.Contains(t, report, "[review] admission: bank-"+policy+": The 0.7.1 admission policy is missing.")
				return
			}
			found := slices.DeleteFunc(findings(report, "blocker", "review", "unknown"), func(line string) bool {
				return strings.Contains(line, "] images: ") // envFrom can also supply helper images.
			})
			require.Equal(t, test.want, found, "%s", report)
			require.Contains(t, report, "[unknown] admission: policy contents:")
			require.NotContains(t, report, canary)
		})
	}
}

// Each Deployment shows its own policy prefix. A damaged prefix must not give findings about other names.
func TestAdmissionWithDamagedRecords(t *testing.T) {
	t.Parallel()
	const failure = "[review] admission: openbao-operator-openbao-enforce-managed-image-digests: " +
		"The failure policy is not Fail."
	incomplete := func(read string) string {
		return "[unknown] admission: " + read + ": The read did not succeed: incomplete."
	}
	lost := func(component string) string {
		return "[unknown] admission: openbao-operator-" + component +
			": The policy name prefix is not known, so its policies cannot be matched."
	}
	// admission returns the admission findings after a change to records of an installation with one wrong policy.
	admission := func(t *testing.T, change func(*fixture)) []string {
		t.Helper()
		i := healthy()
		ignoreFailures(i)
		f := collect(t, i, nil)
		change(f)
		return slices.DeleteFunc(findings(f.assess(), "blocker", "review", "unknown"), func(line string) bool {
			return !strings.Contains(line, "] admission: ")
		})
	}
	const controller, provisioner = "openbao-operator-controller", "openbao-operator-provisioner"
	for _, name := range []string{controller, provisioner} {
		for _, field := range []string{"managedBy", "component", "total", "overrides"} {
			t.Run(name+" "+field, func(t *testing.T) {
				t.Parallel()
				found := admission(t, func(f *fixture) { f.item("deployments", name, change(field, 7.5)) })
				require.Contains(t, found, failure)
				require.Contains(t, found, incomplete("deployments (operator)"))
			})
		}
	}
	for name, value := range map[string]any{
		"missing": missing, "null": nil, "text": "openbao-operator-", "number": list{7}, "null item": list{nil},
		"part of the defaults": list{"openbao-operator-", 7}, "wrong order": list{"", "openbao-operator-"},
		"three": list{"openbao-operator-", "", "bank-"}, "two others": list{"openbao-operator-", "bank-"},
		"no name": list{"Not a prefix"}, "nested": list{list{"openbao-operator-"}},
	} {
		t.Run("prefixes "+name, func(t *testing.T) {
			t.Parallel()
			one := func(f *fixture) { f.item("deployments", provisioner, change("policyPrefixes", value)) }
			require.Equal(t, []string{lost("provisioner"), failure, incomplete("deployments (operator)")}, admission(t, one))
			both := func(f *fixture) {
				one(f)
				f.item("deployments", controller, change("policyPrefixes", value))
			}
			require.Equal(t, []string{lost("controller"), lost("provisioner"), incomplete("deployments (operator)")},
				admission(t, both))
		})
	}

	// The collector and the assessment accept the same length.
	for length, known := range map[int]bool{252: true, 253: false} {
		prefix := strings.Repeat("a", length-1) + "-"
		i := healthy()
		setEnv(i[deployments][1], "OPERATOR_NAME_PREFIX", prefix)
		collected := findings(collect(t, i, nil).assess(), "unknown")
		damaged := admission(t, func(f *fixture) {
			f.item("deployments", provisioner, change("policyPrefixes", list{prefix}))
		})
		if known {
			require.Empty(t, collected)
			require.NotContains(t, damaged, lost("provisioner"))
			require.NotContains(t, damaged, incomplete("deployments (operator)"))
		} else {
			require.Equal(t, []string{lost("provisioner")}, collected)
			require.Equal(t, []string{lost("provisioner"), failure, incomplete("deployments (operator)")}, damaged)
		}
	}

	// Without all policies and bindings, a comparison can be wrong.
	require.Equal(t, []string{incomplete("policies (cluster)")}, admission(t, func(f *fixture) {
		f.item("policies", "validate-openbaorestore", change("failurePolicy", 7))
	}))
	require.Equal(t, []string{incomplete("bindings (cluster)")}, admission(t, func(f *fixture) {
		f.item("bindings", "validate-openbaorestore", change("deny", "true"))
	}))
}

// The total includes old Pods, which can remain after all new Pods are ready.
func TestDeploymentRollout(t *testing.T) {
	t.Parallel()
	for n, name := range []string{"openbao-operator-controller", "openbao-operator-provisioner"} {
		unfinished := func(counts string) []string {
			return []string{"[blocker] version: " + name + ": The Deployment is not fully rolled out: " + counts + " exist."}
		}
		unclear := []string{"[unknown] version: " + name + ": The replica counts are not known."}
		for title, test := range map[string]struct {
			wanted int
			status object
			want   []string
		}{
			"settled":       {1, object{}, nil},
			"three settled": {3, object{"replicas": 3, "readyReplicas": 3, "updatedReplicas": 3}, nil},
			"old Pod":       {1, object{"replicas": 2}, unfinished("1 of 1 replicas are ready, 1 are updated, and 2")},
			"old Pod of three": {3, object{"replicas": 4, "readyReplicas": 3, "updatedReplicas": 3},
				unfinished("3 of 3 replicas are ready, 3 are updated, and 4")},
			"surplus updated Pod": {1, object{"replicas": 2, "readyReplicas": 2, "updatedReplicas": 2},
				unfinished("2 of 1 replicas are ready, 2 are updated, and 2")},
			"no replicas wanted": {0, object{"replicas": 0, "readyReplicas": 0, "updatedReplicas": 0},
				unfinished("0 of 0 replicas are ready, 0 are updated, and 0")},
			"no Pod":        {1, object{"replicas": 0}, unfinished("1 of 1 replicas are ready, 1 are updated, and 0")},
			"no total":      {1, object{"replicas": nil}, unclear},
			"invalid total": {1, object{"replicas": "1"}, unclear},
			"no total, old revision": {1, object{"replicas": nil, "updatedReplicas": 0},
				unfinished("1 of 1 replicas are ready, 0 are updated, and ?")},
			"old Pod, old status": {1, object{"replicas": 2, "observedGeneration": 0},
				[]string{"[unknown] version: " + name + ": The Deployment status is not current."}},
		} {
			t.Run(name+" "+title, func(t *testing.T) {
				t.Parallel()
				i := healthy()
				d := i[deployments][n].(object)
				d["spec"].(object)["replicas"] = test.wanted
				maps.Copy(d["status"].(object), test.status)
				require.Equal(t, test.want, findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))
			})
		}

		// A damaged total does not hide the other counts.
		for kind, value := range map[string]any{
			"missing": missing, "text": "1", "list": list{1}, "boolean": true, "negative": -1, "fraction": 1.5,
		} {
			t.Run(name+" damaged "+kind, func(t *testing.T) {
				t.Parallel()
				f := collect(t, healthy(), nil)
				f.item("deployments", name, change("total", value))
				report := f.assess()
				require.Empty(t, findings(report, "blocker", "review"))
				require.Contains(t, report, unclear[0])
				require.Contains(t, report, "[unknown] version: deployments (operator): The read did not succeed: incomplete.")
				f.item("deployments", name, change("ready", 0))
				require.Equal(t, unfinished("0 of 1 replicas are ready, 1 are updated, and ?"),
					findings(f.assess(), "blocker", "review"))
			})
		}
	}
}

// A StatefulSet can have extra Pods while its other counts, revisions, and generations match.
func TestStatefulSetPodCount(t *testing.T) {
	t.Parallel()
	// pool returns an installation in which only the status of the named pool differs from a settled one.
	pool := func(name string, wanted int, strategy string, status object) installation {
		i := healthy()
		if name == readPool {
			i[sets] = append(i[sets], healthy()[sets]...)
			i.at(clusters, "spec")["readReplicas"] = object{"replicas": wanted}
			for n := range wanted {
				claim := healthy()[claims][n].(object)
				within(claim, "metadata")["name"] = fmt.Sprintf("data-bao-read-%d", n)
				i[claims] = append(i[claims], claim)
			}
		}
		set := i[sets][len(i[sets])-1].(object)
		within(set, "metadata")["name"] = name
		within(set, "spec")["replicas"] = wanted
		within(set, "spec", "updateStrategy")["type"] = strategy
		counts := within(set, "status")
		counts["replicas"], counts["readyReplicas"], counts["updatedReplicas"] = wanted, wanted, wanted
		maps.Copy(counts, status)
		return i
	}
	check := func(t *testing.T, i installation, want ...string) {
		t.Helper()
		report := collect(t, i, nil).assess()
		require.ElementsMatch(t, want, findings(report, "blocker", "review", "unknown"), "%s", report)
		require.Equal(t, len(want) == 0, strings.Contains(report, "[no issue found] operations"), "%s", report)
	}
	for name, wanted := range map[string]int{"bao": 3, readPool: 1} {
		blocker, unknown := "[blocker] operations: team/"+name+": ", "[unknown] operations: team/"+name+": "
		extra := fmt.Sprintf("%s%d Pods exist, but %d are wanted.", blocker, wanted+1, wanted)
		unready := fmt.Sprintf("%s0 of %d replicas are ready.", blocker, wanted)
		for _, strategy := range []string{"RollingUpdate", "OnDelete"} {
			revision := []string{blocker + "The rollout is not finished."}
			unclear := revision
			if strategy == "OnDelete" {
				revision = []string{"[review] operations: team/" + name +
					": The revisions differ. Confirm that no rollout is pending."}
				unclear = append(slices.Clone(revision), unknown+"The Pod count is not known.")
			}
			for title, test := range map[string]struct {
				status object
				want   []string
			}{
				"settled":   {object{}, nil},
				"extra Pod": {object{"replicas": wanted + 1}, []string{extra}},
				"missing Pod": {object{"replicas": wanted - 1},
					[]string{fmt.Sprintf("%s%d Pods exist, but %d are wanted.", blocker, wanted-1, wanted)}},
				"extra Pod, other revision": {object{"replicas": wanted + 1, "updateRevision": "bao-2"}, []string{extra}},
				"extra Pod, not ready":      {object{"replicas": wanted + 1, "readyReplicas": 0}, []string{unready}},
				"extra Pod, old status": {object{"replicas": wanted + 1, "observedGeneration": 0},
					[]string{unknown + "The StatefulSet status is not current."}},
				"other revision":           {object{"updateRevision": "bao-2"}, revision},
				"no total":                 {object{"replicas": nil}, []string{unknown + "The rollout status is not known."}},
				"invalid total":            {object{"replicas": "3"}, []string{unknown + "The rollout status is not known."}},
				"no total, not ready":      {object{"replicas": nil, "readyReplicas": 0}, []string{unready}},
				"no total, other revision": {object{"replicas": nil, "updateRevision": "bao-2"}, unclear},
			} {
				t.Run(name+" "+strategy+" "+title, func(t *testing.T) {
					t.Parallel()
					if strategy == "OnDelete" && name == "bao" {
						test.want = append(test.want, blocker+"Verify the switch to RollingUpdate on a compatible release.")
					}
					check(t, pool(name, wanted, strategy, test.status), test.want...)
				})
			}
		}
	}

	// Unlike an operator Deployment, a read pool can have no replicas.
	const readers = "operations: team/bao-read: "
	for title, test := range map[string]struct {
		status object
		want   []string
	}{
		"settled":           {object{}, nil},
		"no other counts":   {object{"readyReplicas": nil, "updatedReplicas": nil}, nil},
		"Pod still present": {object{"replicas": 1}, []string{"[blocker] " + readers + "1 Pods exist, but 0 are wanted."}},
		"no total":          {object{"replicas": nil}, []string{"[unknown] " + readers + "The rollout status is not known."}},
	} {
		t.Run("no readers "+title, func(t *testing.T) {
			t.Parallel()
			check(t, pool(readPool, 0, "RollingUpdate", test.status), test.want...)
		})
	}

	// A damaged total does not hide the other evidence.
	for kind, value := range map[string]any{
		"missing": missing, "text": "3", "list": list{3}, "boolean": true, "negative": -1, "fraction": 3.5,
	} {
		t.Run("damaged "+kind, func(t *testing.T) {
			t.Parallel()
			f := collect(t, healthy(), nil)
			f.item("statefulsets", "", change("total", value))
			report := f.assess()
			require.Empty(t, findings(report, "blocker", "review"))
			require.Contains(t, report, "[unknown] operations: team/bao: The rollout status is not known.")
			require.Contains(t, report,
				"[unknown] operations: statefulsets (all namespaces): The read did not succeed: incomplete.")
			for _, proven := range []struct {
				field string
				value any
				want  string
			}{
				{"sameRevision", false, "The rollout is not finished."},
				{"partition", 2, "The rollout is held at partition 2."},
				{"ready", 0, "0 of 3 replicas are ready."},
			} {
				f.item("statefulsets", "", change(proven.field, proven.value))
				require.Equal(t, []string{"[blocker] operations: team/bao: " + proven.want},
					findings(f.assess(), "blocker", "review"))
			}
		})
	}
}

const unsafeAdmission = "OPENBAO_UNSAFE_ADMISSION_DISABLED"

// Only a value that the Deployment shows can say whether the manager checks its policies.
func TestUnsafeAdmissionSetting(t *testing.T) {
	t.Parallel()
	const disabled = "[review] admission: openbao-operator-controller: Admission policy checks are disabled."
	const unclear = "[unknown] admission: openbao-operator-controller: The value of " + unsafeAdmission +
		" is not known. Check its source."
	const policy = "[review] admission: openbao-operator-openbao-enforce-managed-image-digests: " +
		"The failure policy is not Fail."
	text := func(value string) object { return object{"value": value} }
	reference := func(kind string) object {
		return object{"valueFrom": object{kind: object{"name": canary, "key": canary}}}
	}
	source := func(kind, prefix string) object { return object{"prefix": prefix, kind: object{"name": canary}} }
	secret, other := source("secretRef", ""), source("secretRef", "OTHER_")
	for name, test := range map[string]struct {
		env     object
		envFrom list
		want    []string
	}{
		"true":                        {text("true"), nil, []string{disabled}},
		"true with spaces":            {text(" TRUE\n"), nil, []string{disabled}},
		"true instead of envFrom":     {text("true"), list{secret}, []string{disabled}},
		"absent":                      {nil, nil, nil},
		"false":                       {text("false"), nil, nil},
		"other text":                  {text(canary), nil, nil},
		"text that is no reference":   {text("$$(" + canary + ")"), nil, nil},
		"false instead of envFrom":    {text("false"), list{secret}, nil},
		"empty instead of envFrom":    {text(""), list{secret}, nil},
		"no value instead of envFrom": {object{}, list{secret}, nil},
		"envFrom with other names":    {nil, list{other}, nil},
		"ConfigMap in envFrom":        {nil, list{source("configMapRef", "")}, []string{unclear}},
		"Secret in envFrom":           {nil, list{secret}, []string{unclear}},
		"envFrom with a prefix":       {nil, list{source("secretRef", "OPENBAO_")}, []string{unclear}},
		"second source in envFrom":    {nil, list{other, secret}, []string{unclear}},
		"ConfigMap key":               {reference("configMapKeyRef"), nil, []string{unclear}},
		"Secret key":                  {reference("secretKeyRef"), nil, []string{unclear}},
		"Pod field":                   {reference("fieldRef"), nil, []string{unclear}},
		"reference":                   {text("$(" + canary + ")"), nil, []string{unclear}},
		"reference after a dollar":    {text("$$$(" + canary + ")"), nil, []string{unclear}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			d := manager(i[deployments][0])
			if test.env != nil {
				test.env["name"] = unsafeAdmission
				d["env"] = append(d["env"].(list), test.env)
			}
			if test.envFrom != nil {
				d["envFrom"] = test.envFrom
			}
			// The policies are compared in each case.
			ignoreFailures(i)
			f := collect(t, i, nil)
			report := f.assess()
			found := slices.DeleteFunc(findings(report, "blocker", "review", "unknown"), func(line string) bool {
				return strings.Contains(line, "] images: ") // envFrom can also supply helper images.
			})
			require.Equal(t, append(slices.Clone(test.want), policy), found, "%s", report)
			data, err := os.ReadFile(f.inventory)
			require.NoError(t, err)
			require.NotContains(t, string(data)+report, canary)
			require.NotRegexp(t, `valueFrom|KeyRef|fieldRef|secretRef|configMapRef|OTHER_`, string(data))
			require.NotRegexp(t, `(?i) (secrets?|configmaps?)( |$)`, f.calls)
		})
	}

	// An invalid value in the inventory does not show the setting either.
	f := collect(t, healthy(), nil)
	f.item("deployments", "openbao-operator-controller", change("admissionDisabled", "true"))
	require.Contains(t, findings(f.assess(), "review", "unknown"), unclear)
	require.Empty(t, findings(f.assess(), "review"))
}

// A source can supply only a missing setting whose name is its prefix and at least one more character.
func TestEnvFromPrefix(t *testing.T) {
	t.Parallel()
	const subject = ": openbao-operator-controller: "
	const flag = "[unknown] admission" + subject + "The value of " + unsafeAdmission + " is not known. Check its source."
	const prefix = "[unknown] admission" + subject +
		"The policy name prefix is not known, so its policies cannot be matched."
	const name, account = "OPERATOR_NAME_PREFIX", "OPERATOR_SERVICE_ACCOUNT_NAME"
	image := func(settings string) string {
		return "[unknown] images" + subject + "envFrom can supply these helper image settings: " + settings +
			". Check its sources."
	}
	images := image("OPERATOR_INIT_IMAGE, OPERATOR_BACKUP_IMAGE, OPERATOR_UPGRADE_IMAGE, " +
		"OPERATOR_INIT_IMAGE_REPOSITORY, OPERATOR_BACKUP_IMAGE_REPOSITORY, OPERATOR_UPGRADE_IMAGE_REPOSITORY")
	empty := object{name: "", account: "", unsafeAdmission: ""}
	for _, setting := range []string{"INIT", "BACKUP", "UPGRADE"} {
		empty["OPERATOR_"+setting+"_IMAGE"], empty["OPERATOR_"+setting+"_IMAGE_REPOSITORY"] = "", ""
	}
	own := object{account: "openbao-operator-controller"}
	for title, test := range map[string]struct {
		prefixes list
		env      object
		want     []string
	}{
		"no prefix":                    {list{nil}, nil, []string{flag, prefix, images}},
		"empty prefix":                 {list{""}, nil, []string{flag, prefix, images}},
		"no prefix, all settings":      {list{nil}, empty, nil},
		"other prefix":                 {list{"OTHER_"}, nil, nil},
		"other case":                   {list{"operator_"}, nil, nil},
		"middle of the names":          {list{"_IMAGE", "ADMISSION_", "NAME_"}, nil, nil},
		"operator settings":            {list{"OPERATOR_"}, nil, []string{prefix, images}},
		"other settings":               {list{"OPENBAO_"}, nil, []string{flag}},
		"one more character":           {list{strings.TrimSuffix(unsafeAdmission, "D")}, nil, []string{flag}},
		"full name of the flag":        {list{unsafeAdmission}, nil, nil},
		"longer than the flag":         {list{unsafeAdmission + "_"}, nil, nil},
		"full name of the prefix":      {list{name}, nil, nil},
		"full name of the account":     {list{account}, nil, nil},
		"full name of a repository":    {list{"OPERATOR_INIT_IMAGE_REPOSITORY"}, nil, nil},
		"full name of an image":        {list{"OPERATOR_INIT_IMAGE"}, nil, []string{image("OPERATOR_INIT_IMAGE_REPOSITORY")}},
		"second source":                {list{"OTHER_", "OPENBAO_"}, nil, []string{flag}},
		"two other sources":            {list{"OTHER_", unsafeAdmission}, nil, nil},
		"two sources":                  {list{"OPENBAO_", "OPERATOR_NAME_"}, nil, []string{flag, prefix}},
		"explicit prefix":              {list{"OPERATOR_"}, object{name: "openbao-operator"}, []string{images}},
		"account, missing prefix":      {list{"OPERATOR_"}, own, []string{prefix, images}},
		"account, empty prefix":        {list{"OPERATOR_"}, object{name: " ", account: own[account]}, []string{images}},
		"account, no prefix source":    {list{"OPERATOR_SERVICE_"}, own, nil},
		"missing account":              {list{"OPERATOR_SERVICE_"}, nil, []string{prefix}},
		"missing account, empty name":  {list{"OPERATOR_SERVICE_"}, object{name: ""}, []string{prefix}},
		"missing account, prefix":      {list{"OPERATOR_SERVICE_"}, object{name: "openbao-operator-"}, nil},
		"prefix with a reference":      {list{"OTHER_"}, object{name: "$(" + canary + ")"}, []string{prefix}},
		"account with a reference":     {list{"OTHER_"}, object{account: "$(" + canary + ")"}, []string{prefix}},
		"account that is no reference": {list{"OTHER_"}, object{account: "$$(" + canary + ")"}, nil},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			d := i[deployments][0]
			setEnv(d, name, test.env[name])
			setEnv(d, account, test.env[account])
			for setting, value := range test.env {
				setEnv(d, setting, value)
			}
			sources := make(list, 0, len(test.prefixes))
			for _, p := range test.prefixes {
				source := object{"secretRef": object{"name": canary}}
				if p != nil {
					source["prefix"] = p
				}
				sources = append(sources, source)
			}
			manager(d)["envFrom"] = sources
			f := collect(t, i, nil)
			report := f.assess()
			require.Equal(t, test.want, findings(report, "blocker", "review", "unknown"), "%s", report)
			data, err := os.ReadFile(f.inventory)
			require.NoError(t, err)
			require.NotContains(t, string(data)+report, canary)
			require.NotRegexp(t, `OTHER_|secretRef|envFrom`, string(data))
		})
	}
}

// The manager adds a hyphen to OPERATOR_NAME_PREFIX, but not to a prefix from the ServiceAccount.
func TestAdmissionPrefixWithoutAHyphen(t *testing.T) {
	t.Parallel()
	const policy = "openbao-enforce-managed-image-digests"
	audit := func(i installation) { i.at(bindings, "spec")["validationActions"] = list{"Audit"} }
	other := func(i installation) {
		o := healthy()
		rename(o, "bank-")
		audit(o)
		i[policies], i[bindings] = append(i[policies], o[policies]...), append(i[bindings], o[bindings]...)
	}
	for name, test := range map[string]struct {
		installed       string // The prefix of the installed policies.
		prefix, account any
		change          func(installation)
		want            int
		first           string
	}{
		"ServiceAccount":                     {installed: "bank", account: "bankcontroller"},
		"ServiceAccount, other installation": {installed: "bank", account: "bankcontroller", change: other},
		"ServiceAccount, binding with Audit": {"bank", nil, "bankcontroller", audit, 1,
			"bank" + policy + ": The binding does"},
		"ServiceAccount with a hyphen":        {"bank", nil, "bank-controller", nil, 15, "bank-" + policy + ": The 0.7.1"},
		"ServiceAccount, policies with one":   {"bank-", nil, "bankcontroller", nil, 15, "bank" + policy + ": The 0.7.1"},
		"explicit prefix":                     {"bank", "bank", "bankcontroller", nil, 15, "bank-" + policy + ": The 0.7.1"},
		"explicit prefix, policies with one":  {installed: "bank-", prefix: "bank", account: "bankcontroller"},
		"prefix that looks like a policy":     {installed: "openbao-lock-", prefix: "openbao-lock"},
		"ServiceAccount that names no prefix": {installed: "", account: "controller"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			rename(i, test.installed)
			for _, d := range i[deployments] {
				setEnv(d, "OPERATOR_NAME_PREFIX", test.prefix)
				setEnv(d, "OPERATOR_SERVICE_ACCOUNT_NAME", test.account)
			}
			if test.change != nil {
				test.change(i)
			}
			report := collect(t, i, nil).assess()
			found := findings(report, "blocker", "review", "unknown")
			require.Len(t, found, test.want, "%s", report)
			if test.want > 0 {
				require.Contains(t, found[0], "[review] admission: "+test.first)
			}
		})
	}
}

// The operator releases a restore only with all of these records. See restoreRecoveryReleased.
func TestRestoreRelease(t *testing.T) {
	t.Parallel()
	released := func(disposition string) object {
		return object{"phase": "Unknown", "administratorDisposition": disposition, "completionTime": "2026-01-01T00:00:00Z",
			"conditions": list{object{"type": "RecoveryReleased", "status": "True", "observedGeneration": 2}}}
	}
	condition := func(key string, value any) func(object) {
		return func(status object) { status["conditions"].(list)[0].(object)[key] = value }
	}
	const uncertain = "[blocker] operations: team/again: " +
		"The restore outcome is unknown and its release is not confirmed. Recover it first."
	const kept = "[review] operations: team/again: "
	for name, test := range map[string]struct {
		disposition string
		change      func(object)
		want        string
	}{
		"Resume": {"Resume", func(object) {},
			kept + "Management resumed, but the snapshot outcome is still unknown. Check the restored data."},
		"Abandon": {"Abandon", func(object) {},
			kept + "An administrator took over this restore. Confirm that the manual recovery is complete."},
		"no disposition":      {"Resume", func(s object) { delete(s, "administratorDisposition") }, uncertain},
		"unknown disposition": {"Later", func(object) {}, uncertain},
		"no completion time":  {"Resume", func(s object) { delete(s, "completionTime") }, uncertain},
		"no condition":        {"Resume", func(s object) { delete(s, "conditions") }, uncertain},
		"not released":        {"Resume", condition("status", "False"), uncertain},
		"unknown release":     {"Abandon", condition("status", "Unknown"), uncertain},
		"older generation":    {"Resume", condition("observedGeneration", 1), uncertain},
		"no generation":       {"Resume", condition("observedGeneration", nil), uncertain},
		"other condition":     {"Resume", condition("type", "Ready"), uncertain},
		"still running": {"Resume", func(s object) { s["phase"] = "Running" },
			"[blocker] operations: team/again: The restore is in phase Running."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			status := released(test.disposition)
			test.change(status)
			i[restores] = list{object{
				"metadata": object{"namespace": "team", "name": "again", "generation": 2}, "status": status}}
			report := collect(t, i, nil).assess()
			require.Equal(t, []string{test.want}, findings(report, "blocker", "review", "unknown"), "%s", report)
		})
	}

	// Without generations, a condition cannot show that it describes this request.
	i := healthy()
	status := released("Resume")
	condition("observedGeneration", nil)(status)
	i[restores] = list{object{"metadata": object{"namespace": "team", "name": "again"}, "status": status}}
	require.Contains(t, collect(t, i, nil).assess(), uncertain)
}

// The rules match ValidateAuditFileStorageConfiguration and validateAuditFileStoragePodMounts.
func TestAuditStorage(t *testing.T) {
	t.Parallel()
	const storage = "storage: team/bao: "
	const outside = "[blocker] " + storage + "An audit file path is outside the audit mount. Change it before the upgrade."
	const mount = "[blocker] " + storage + "The audit mount is outside /openbao/audit. Migrate it before the upgrade."
	const override = "[blocker] " + storage + "A container with the audit mount sets PATH. Remove it before the upgrade."
	const unclear = "[unknown] " + storage + "The path of an audit file is not known."
	file := func(path any) object { return object{"type": "file", "fileOptions": object{"filePath": path}} }
	legacy := func(options any) object { return object{"type": "file", "options": options} }
	request := func(path, file string) object {
		return object{"path": path, "auditDevice": object{"type": "file", "fileOptions": object{"filePath": file}}}
	}
	spec := func(mountPath any, devices ...any) func(installation) {
		return func(i installation) {
			i.at(clusters, "spec")["auditFileStorage"] = object{"mode": "ManagedPVC", "mountPath": mountPath}
			i.at(clusters, "spec")["audit"] = devices
		}
	}
	const padded = "[review] " + storage +
		"A self-init audit file path has outer spaces. 0.8 rejects it if self-init still has to run."
	selfInit := func(initialized, selfInitialized any, requests ...any) func(installation) {
		return func(i installation) {
			spec("/openbao/audit/team")(i)
			i.at(clusters, "status")["initialized"] = initialized
			i.at(clusters, "status")["selfInitialized"] = selfInitialized
			i.at(clusters, "spec")["selfInit"] = object{"enabled": true, "requests": requests}
		}
	}
	container := func(path string, env ...any) object {
		return object{"env": env, "volumeMounts": list{object{"name": "audit-file-storage", "mountPath": path}}}
	}
	pod := func(key string, containers ...any) func(installation) {
		return func(i installation) { i.at(sets, "spec", "template", "spec")[key] = containers }
	}
	path := object{"name": "PATH", "value": canary}
	for name, test := range map[string]struct {
		change func(installation)
		want   []string
	}{
		"below the mount":        {spec("/openbao/audit/team", file("/openbao/audit/team/a/log")), nil},
		"beside the mount":       {spec("/openbao/audit/team", file("/openbao/audit/other.log")), []string{outside}},
		"the mount itself":       {spec("/openbao/audit/team", file("/openbao/audit/team/")), []string{outside}},
		"same start of the name": {spec("/openbao/audit/team", file("/openbao/audit/team-b/log")), []string{outside}},
		"leaves the mount":       {spec("/openbao/audit/team", file("/openbao/audit/team/../log")), []string{outside}},
		"relative":               {spec("/openbao/audit", file("openbao/audit/log")), []string{outside}},
		"second device":          {spec(nil, file("/openbao/audit/a"), file("/var/log/b")), []string{outside}},
		"default mount":          {spec(nil, file("/openbao/audit/log")), nil},
		"blank mount":            {spec(" ", file("/openbao/audit/log")), nil},
		"mount needs cleaning":   {spec(" /openbao//audit/./team/ ", file(" /openbao/audit/team//log ")), nil},
		"mount outside":          {spec("/openbao/audit/../data", file("/openbao/data/log")), []string{mount}},
		"special destinations":   {spec("/openbao/audit", file("stdout"), file(" discard ")), nil},
		"no storage": {func(i installation) { i.at(clusters, "spec")["audit"] = list{file("/var/log/audit")} },
			nil},
		"other device type": {spec("/openbao/audit", object{"type": "socket", "options": object{"file_path": "/x"}}), nil},
		"type with spaces": {spec("/openbao/audit", object{"type": " file ",
			"fileOptions": object{"filePath": "/var/log/audit"}}), []string{outside}},
		"legacy below":   {spec("/openbao/audit", legacy(object{"file_path": "/openbao/audit/log", "mode": 600})), nil},
		"legacy outside": {spec("/openbao/audit", legacy(object{"file_path": "/var/log/audit"})), []string{outside}},
		"legacy stdout":  {spec("/openbao/audit", legacy(object{"file_path": "stdout"})), nil},
		"structured first": {spec("/openbao/audit", object{"type": "file", "options": object{"file_path": "/var/log/audit"},
			"fileOptions": object{"filePath": "/openbao/audit/log"}}), nil},
		"structured first, outside": {spec("/openbao/audit", object{"type": "file",
			"options": object{"file_path": "/openbao/audit/log"}, "fileOptions": object{"filePath": "/var/log/audit"}}),
			[]string{outside}},
		"legacy without a path": {spec("/openbao/audit", legacy(object{"mode": "0600"})), []string{unclear}},
		"legacy with an object": {spec("/openbao/audit", legacy(object{"file_path": object{"x": canary}})),
			[]string{unclear}},
		"legacy text":     {spec("/openbao/audit", legacy(canary)), []string{unclear}},
		"no options":      {spec("/openbao/audit", object{"type": "file"}), []string{unclear}},
		"self-init below": {selfInit(true, true, request("sys/audit/file", "/openbao/audit/team/log")), nil},
		"self-init outside": {selfInit(true, true, request(" sys/audit/file", " /openbao/audit/log")),
			[]string{outside}},
		"self-init other path": {selfInit(true, true, request("sys/auth/file", "/openbao/audit/log")), nil},
		"self-init disabled": {func(i installation) {
			selfInit(nil, nil, request("sys/audit/file", "/openbao/audit/log"))(i)
			i.at(clusters, "spec", "selfInit")["enabled"] = false
		}, nil},
		// The operator renders requests until either status reports completion. Only then does it accept a leading slash
		// and reject a padded path.
		"slash, pending": {selfInit(nil, false, request("/sys/audit/file", "/openbao/audit/log")),
			[]string{outside}},
		"slash, initialized":      {selfInit(true, false, request("/sys/audit/file", "/openbao/audit/log")), nil},
		"slash, self-initialized": {selfInit(false, true, request("/sys/audit/file", "/openbao/audit/log")), nil},
		"padded, pending": {selfInit(nil, nil, request("sys/audit/file", "/openbao/audit/team/log ")),
			[]string{padded}},
		"padded stdout, pending": {selfInit(nil, nil, request("/sys/audit/file", " stdout")), []string{padded}},
		"padded outside, pending": {selfInit(nil, nil, request("sys/audit/file", " /var/log")),
			[]string{outside, padded}},
		"padded, initialized":      {selfInit(true, nil, request("sys/audit/file", " stdout")), nil},
		"padded, self-initialized": {selfInit(nil, true, request("sys/audit/file", " /openbao/audit/team/log")), nil},

		"container mount":         {pod("containers", container("/openbao/audit/team")), nil},
		"container mount outside": {pod("containers", container("/var/log")), []string{mount}},
		"unclean mount":           {pod("containers", container("/openbao/audit/")), []string{mount}},
		"container PATH":          {pod("containers", container("/openbao/audit", path)), []string{override}},
		"init container PATH":     {pod("initContainers", container("/openbao/audit", path)), []string{override}},
		"PATH from a Secret": {pod("containers", container("/openbao/audit", object{"name": "PATH",
			"valueFrom": object{"secretKeyRef": object{"name": canary, "key": canary}}})), []string{override}},
		"both": {pod("containers", container("/var/log", path)), []string{mount, override}},
		"PATH in another container": {pod("containers", container("/openbao/audit"),
			object{"env": list{path}, "volumeMounts": list{object{"name": "data", "mountPath": "/openbao/data"}}}), nil},
		"other variable": {pod("containers",
			container("/openbao/audit", object{"name": "LD_LIBRARY_PATH", "value": "/x"})), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			test.change(i)
			f := collect(t, i, nil)
			report := f.assess()
			var found []string
			for _, line := range findings(report, "blocker", "review", "unknown") {
				if strings.Contains(line, storage) {
					found = append(found, line)
				}
			}
			require.ElementsMatch(t, test.want, found, "%s", report)
			data, err := os.ReadFile(f.inventory)
			require.NoError(t, err)
			for _, private := range []string{canary, "/openbao/", "/var/log", "PATH"} {
				require.NotContains(t, string(data), private)
			}
		})
	}
}

// The operator takes the environment from the cluster but keeps the mounts of the StatefulSet.
func TestRequestedPath(t *testing.T) {
	t.Parallel()
	const requested = "[blocker] storage: team/bao: The PKCS#11 runtime settings map PATH, " +
		"and OpenBao mounts audit storage. Remove the mapping before the upgrade."
	const live = "[blocker] storage: team/bao: A container with the audit mount sets PATH. Remove it before the upgrade."
	runtime := func(field string, names ...string) func(installation) {
		return func(i installation) {
			mappings := make(list, 0, len(names))
			for _, name := range names {
				mappings = append(mappings, object{"name": name, "secretKey": canary})
			}
			unseal := i.at(clusters, "spec", "unseal")
			unseal["type"], unseal["credentialsSecretRef"] = "pkcs11", object{"name": canary}
			within(unseal, "pkcs11", "runtime")[field] = mappings
			i.at(clusters, "spec")["auditFileStorage"] = object{"mode": "ManagedPVC"}
		}
	}
	unseal := func(field string, value any) func(installation) {
		return func(i installation) { i.at(clusters, "spec", "unseal")[field] = value }
	}
	noStorage := func(i installation) { delete(i.at(clusters, "spec"), "auditFileStorage") }
	mounted := func(container string, env ...any) func(installation) {
		return func(i installation) {
			i.at(sets, "spec", "template", "spec")["containers"] = list{object{"name": container, "env": env,
				"volumeMounts": list{object{"name": "audit-file-storage", "mountPath": "/openbao/audit"}}}}
		}
	}
	// readers adds a read-replica StatefulSet. Only this one mounts audit storage.
	readers := func(i installation) {
		data, err := json.Marshal(i[sets][0])
		require.NoError(t, err)
		voters := object{}
		require.NoError(t, json.Unmarshal(data, &voters))
		mounted("openbao")(i)
		i.at(sets, "metadata")["name"] = readPool
		i[sets] = append(i[sets], voters)
		within(i.at(clusters, "spec"), "readReplicas")["replicas"] = 3
	}
	// unrelated adds a StatefulSet with an audit mount that this cluster does not own.
	unrelated := func(field string, value any) func(installation) {
		return func(i installation) {
			owned := i[sets][0]
			data, err := json.Marshal(owned)
			require.NoError(t, err)
			other := object{}
			require.NoError(t, json.Unmarshal(data, &other))
			i[sets][0] = other
			mounted("openbao")(i)
			within(other, "metadata")["name"] = "other"
			switch field {
			case "namespace":
				within(other, "metadata")[field] = value
			case "cluster":
				within(other, "metadata", "labels")["openbao.org/cluster"] = value
			default:
				within(other, "metadata")["ownerReferences"] = value
			}
			i[sets] = append(i[sets], owned)
		}
	}
	all := func(changes ...func(installation)) []func(installation) { return changes }
	env, fileEnv := runtime("env", "HSM_URL", "PATH"), runtime("fileEnv", "HSM_CONF", "PATH")
	otherNames := runtime("env", "HSM_PATH", "path")
	pause := func(i installation) { i.at(clusters, "spec")["paused"] = true }
	livePath := mounted("openbao", object{"name": "PATH"})
	for name, test := range map[string]struct {
		changes []func(installation)
		want    []string
	}{
		"env":                      {all(env), []string{requested}},
		"fileEnv":                  {all(fileEnv), []string{requested}},
		"paused":                   {all(env, pause), []string{requested}},
		"other names":              {all(otherNames, runtime("fileEnv", "PATHS")), nil},
		"static seal":              {all(env, unseal("type", "static")), nil},
		"default seal":             {all(env, unseal("type", nil)), nil},
		"other seal":               {all(fileEnv, unseal("type", "kmip")), nil},
		"no credentials":           {all(env, unseal("credentialsSecretRef", nil)), nil},
		"no audit storage":         {all(env, noStorage), nil},
		"env, retained mount":      {all(env, noStorage, mounted("openbao")), []string{requested}},
		"fileEnv, retained mount":  {all(fileEnv, noStorage, mounted("openbao")), []string{requested}},
		"retained reader mount":    {all(env, noStorage, readers), []string{requested}},
		"sidecar mount":            {all(env, noStorage, mounted("sidecar")), nil},
		"mount in other namespace": {all(env, noStorage, unrelated("namespace", "other")), nil},
		"mount of other cluster":   {all(env, noStorage, unrelated("cluster", "other")), nil},
		"mount without owner":      {all(env, noStorage, unrelated("owner", nil)), nil},
		"retained mount, no PATH":  {all(otherNames, noStorage, mounted("openbao")), nil},
		"requested and live":       {all(env, livePath), []string{requested, live}},
		"live":                     {all(otherNames, livePath), []string{live}},
		"live PATH in a sidecar":   {all(otherNames, mounted("sidecar", object{"name": "PATH"})), []string{live}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := healthy()
			for _, change := range test.changes {
				change(i)
			}
			f := collect(t, i, nil)
			report := f.assess()
			var found []string
			for _, line := range findings(report, "blocker", "review", "unknown") {
				if strings.Contains(line, "PATH") {
					found = append(found, line)
				}
			}
			require.ElementsMatch(t, test.want, found, "%s", report)
			data, err := os.ReadFile(f.inventory)
			require.NoError(t, err)
			for _, private := range []string{canary, "PATH", "HSM_", "pkcs11", "credentials"} {
				require.NotContains(t, string(data), private)
			}
		})
	}

	// Use only values that the collector can write. Another value or no value is not evidence.
	const unknown = "[unknown] storage: team/bao: The inventory does not show whether PATH from " +
		"the PKCS#11 runtime settings reaches an audit mount."
	invalid := map[string]any{"missing": missing, "null": nil, "text": "yes", "true text": "true", "number": 1,
		"list": list{true}, "object": object{}}
	other := func(value any) map[string]any {
		values := maps.Clone(invalid)
		values["boolean"] = value
		return values
	}
	kept := all(env, noStorage, mounted("openbao"))
	for name, test := range map[string]struct {
		read, field string
		values      map[string]any
		changes     []func(installation)
		want        string
	}{
		"mapping":                   {"clusters", "mapsPath", invalid, all(env), unknown},
		"mapping, retained mount":   {"clusters", "mapsPath", invalid, kept, unknown},
		"request":                   {"clusters", "auditMount", other(true), all(env), unknown},
		"no request":                {"clusters", "auditMount", other(false), all(env, noStorage), unknown},
		"request, retained mount":   {"clusters", "auditMount", other(true), kept, requested},
		"retained mount":            {"statefulsets", "auditMounted", invalid, kept, unknown},
		"retained mount, requested": {"statefulsets", "auditMounted", invalid, all(env, mounted("openbao")), requested},
	} {
		for kind, value := range test.values {
			t.Run(name+" "+kind, func(t *testing.T) {
				t.Parallel()
				i := healthy()
				for _, change := range test.changes {
					change(i)
				}
				f := collect(t, i, nil)
				f.item(test.read, "", change(test.field, value))
				report := f.assess()
				require.Contains(t, report, test.want)
				require.NotContains(t, report, map[string]string{unknown: requested, requested: unknown}[test.want])
				require.Contains(t, report,
					"[unknown] storage: "+test.read+" (all namespaces): The read did not succeed: incomplete.")
			})
		}
	}
}

func TestImageOverrides(t *testing.T) {
	t.Parallel()
	set := func(o object, field string) {
		path := strings.Split(field, ".")
		within(o, path[:len(path)-1]...)[path[len(path)-1]] = "registry.example/" + canary
	}
	for _, field := range []string{"spec.image", "spec.initContainer.image", "spec.backup.image", "spec.upgrade.image",
		"spec.backup.restoreTest.clusterTemplate.image", "spec.backup.restoreTest.clusterTemplate.initContainer.image"} {
		i := healthy()
		set(i[clusters][0].(object), field)
		require.Equal(t, []string{"[review] images: team/bao: Image overrides: " + field + "."},
			findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))
	}
	for _, field := range []string{
		"spec.image", "spec.clusterTemplate.image", "spec.clusterTemplate.initContainer.image",
	} {
		i := healthy()
		restore := object{"metadata": object{"namespace": "team", "name": "again"}, "status": object{"phase": "Completed"}}
		set(restore, field)
		i[restores] = list{restore}
		require.Equal(t, []string{"[review] images: team/again: Image overrides: " + field + "."},
			findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))
	}
}

// The value of a helper image can come from a source that the collector does not read.
func TestHelperImagesFromOtherSources(t *testing.T) {
	t.Parallel()
	const hidden = "[unknown] images: openbao-operator-controller: envFrom can supply these helper image settings: "
	settings := []string{"OPERATOR_INIT_IMAGE", "OPERATOR_BACKUP_IMAGE", "OPERATOR_UPGRADE_IMAGE",
		"OPERATOR_INIT_IMAGE_REPOSITORY", "OPERATOR_BACKUP_IMAGE_REPOSITORY", "OPERATOR_UPGRADE_IMAGE_REPOSITORY"}
	from := func(d any, kind string) { manager(d)["envFrom"] = list{object{kind: object{"name": canary}}} }
	for _, kind := range []string{"configMapRef", "secretRef"} {
		i := healthy()
		setEnv(i[deployments][0], unsafeAdmission, "")
		from(i[deployments][0], kind)
		require.Equal(t, []string{hidden + strings.Join(settings, ", ") + ". Check its sources."},
			findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))

		// An explicit variable replaces the one from envFrom.
		setEnv(i[deployments][0], settings[0], canary)
		f := collect(t, i, nil)
		report := f.assess()
		require.Equal(t, []string{
			"[review] images: openbao-operator-controller: Helper image settings: OPERATOR_INIT_IMAGE.",
			hidden + strings.Join(settings[1:], ", ") + ". Check its sources.",
		}, findings(report, "blocker", "review", "unknown"))
		data, err := os.ReadFile(f.inventory)
		require.NoError(t, err)
		require.NotContains(t, string(data)+report, canary)
		require.NotContains(t, string(data), kind)
		require.NotRegexp(t, `(?i) (secrets?|configmaps?)( |$)`, f.calls)

		for _, name := range settings {
			setEnv(i[deployments][0], name, "")
		}
		require.Empty(t, findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))
	}

	// A reference still shows that the setting has a value.
	i := healthy()
	manager(i[deployments][0])["env"] = append(manager(i[deployments][0])["env"].(list),
		object{"name": settings[1], "valueFrom": object{"configMapKeyRef": object{"name": canary, "key": canary}}})
	require.Equal(t,
		[]string{"[review] images: openbao-operator-controller: Helper image settings: OPERATOR_BACKUP_IMAGE."},
		findings(collect(t, i, nil).assess(), "blocker", "review", "unknown"))
}
