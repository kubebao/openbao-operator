package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	managerSpecs = "test/e2e/Manager_Resilience_test.go"
	outageCase   = "manager-outage-adopts-existing-cluster"
)

func plannedCases(lanes []previewLane) map[string][]string {
	cases := map[string][]string{}
	for _, lane := range lanes {
		for _, id := range lane["expected_case_ids"].([]any) {
			cases[lane["id"].(string)] = append(cases[lane["id"].(string)], id.(string))
		}
	}
	return cases
}

// catalogIDs returns the committed scenarios of the given files, or of every file.
func catalogIDs(t *testing.T, files ...string) []string {
	t.Helper()
	var catalog []struct{ ID, File string }
	if err := readJSON(filepath.Join(repoRoot, "test/e2e/catalog/cases.json"), &catalog); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, scenario := range catalog {
		if len(files) == 0 || slices.Contains(files, scenario.File) {
			ids = append(ids, scenario.ID)
		}
	}
	return ids
}

func TestChangedE2EFilesSelectTheirCases(t *testing.T) {
	manual := catalogIDs(t, "test/e2e/Platform_OpenShift_test.go", "test/e2e/restore_cross_cluster_test.go")
	locks := catalogIDs(t, "test/e2e/Upgrade_Operation_Lock_test.go")
	restores := catalogIDs(t, "test/e2e/restore_minimal_test.go", "test/e2e/backup_restore_test.go")
	var all []string
	for _, id := range catalogIDs(t) {
		if !slices.Contains(manual, id) {
			all = append(all, id)
		}
	}
	file := func(name string) replayCase {
		return replayCase{name: name, paths: []string{"test/e2e/" + name}}
	}
	mixed := file("mixed.go")
	mixed.paths = []string{managerSpecs, "test/e2e/Upgrade_Operation_Lock_test.go", ".trivyignore"}
	labels := file(filepath.Base(managerSpecs))
	labels.name, labels.labels, labels.fork = "request label on a fork", "ci:backup", true
	group := file(filepath.Base(managerSpecs))
	group.name, group.event = "merge group", eventMergeGroup
	tests := []struct {
		replayCase
		want []string
	}{
		{file("Manager_Resilience_test.go"), catalogIDs(t, managerSpecs)},
		{file("Security_Guardrails_test.go"), catalogIDs(t, "test/e2e/Security_Guardrails_test.go")},
		{file("Upgrade_Gateway_test.go"), catalogIDs(t, "test/e2e/Upgrade_Gateway_test.go")},
		{file("Upgrade_Strategies_test.go"), catalogIDs(t, "test/e2e/Upgrade_Strategies_test.go")},
		{file("Cluster_Lifecycle_test.go"), catalogIDs(t, "test/e2e/Cluster_Lifecycle_test.go")},
		{file("Upgrade_Operation_Lock_test.go"), locks},
		{mixed, append(catalogIDs(t, managerSpecs), locks...)},
		{labels, append(catalogIDs(t, managerSpecs), restores...)},
		{group, catalogIDs(t, managerSpecs)},
		{file("restore_minimal_helpers.go"), restores},
		{file("Platform_OpenShift_test.go"), nil},
		{file("README.md"), nil},
		// The consumers of these files are uncertain.
		{file("e2e_suite_test.go"), all},
		{file("deleted_helper.go"), all},
		{file("Deleted_test.go"), all},
		{file("testdata/new.yaml"), all},
	}
	replays := make([]replayCase, len(tests))
	for i, test := range tests {
		replays[i] = test.replayCase
	}
	planner := matrixPlanner(t)
	t.Chdir(repoRoot)
	shellPlans, goPlans := replayPlans(t, replays, shellMatcher), replayPlans(t, replays, goMatcher)
	for i, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := shellPlans[i]
			if !reflect.DeepEqual(plan.Expected, goPlans[i].Expected) || !reflect.DeepEqual(plan.Lanes, goPlans[i].Lanes) {
				t.Error("the matchers produce different plans")
			}
			lanes := plannedCases(plan.Lanes)
			got := slices.Concat(slices.Collect(maps.Values(lanes))...)
			for _, id := range test.want {
				if !slices.Contains(got, id) {
					t.Errorf("%s is not selected", id)
				}
			}
			for lane, ids := range lanes {
				for _, id := range ids {
					if slices.Contains(manual, id) || slices.Contains(locks, id) != (lane == "upgrade-operation-lock") {
						t.Errorf("%s runs in lane %s", id, lane)
					}
				}
			}
			// Without the changed cases, the same routes give the earlier selection.
			usual := plan.Expected
			usual.E2E.Cases = []string{}
			for _, lane := range planner(usual) {
				for _, id := range lane.Cases {
					if !slices.Contains(lanes[lane.ID], id) {
						t.Errorf("lane %s lost %s", lane.ID, id)
					}
				}
			}
		})
	}
}

// Fixtures outside test/e2e add exactly the scenarios that use them.
func TestSharedFixturesSelectTheirCases(t *testing.T) {
	const (
		utils      = "test/utils/utils.go"
		csi        = "test/manifests/csi-hostpath/rbac.yaml"
		gatewayDir = "test/manifests/gateway-api/v1.5.1/"
		gatewayCRD = gatewayDir + "crds/gateway.networking.k8s.io_gateways.yaml"
	)
	gateway := catalogIDs(t, "test/e2e/Upgrade_Gateway_test.go")
	manager := catalogIDs(t, managerSpecs)
	t.Chdir(repoRoot)
	// The full matrix shows every automatic scenario, and the lanes that install the CSI driver.
	var all, storage []string
	for _, lane := range replayPlans(t, []replayCase{{labels: "ci:full-e2e"}}, shellMatcher)[0].Lanes {
		for _, id := range lane["expected_case_ids"].([]any) {
			all = append(all, id.(string))
			if lane["install_csi_hostpath"] == routingTrue {
				storage = append(storage, id.(string))
			}
		}
	}
	if len(storage) == 0 || len(storage) == len(all) || len(gateway) == 0 {
		t.Fatalf("%d of %d scenarios use the CSI driver and %d use Gateway API", len(storage), len(all), len(gateway))
	}
	type fixtureCase struct {
		replayCase
		want   []string
		noJobs bool
	}
	change := func(want []string, paths ...string) fixtureCase {
		return fixtureCase{replayCase: replayCase{name: strings.Join(paths, " "), paths: paths}, want: want}
	}
	tests := []fixtureCase{
		change(all, utils),
		change(all, "test/utils/deleted.go"),
		change(gateway, gatewayDir+"crds/deleted.yaml"),
		change(all, "test/manifests/gateway-api/testdata/crds/unread.yaml"),
		change(storage, "test/manifests/csi-hostpath/testdata/unread.yaml"),
		change(all, "README.md", csi, gatewayCRD, utils),
		change(slices.Concat(gateway, manager), managerSpecs, gatewayCRD),
		change(slices.Concat(gateway, storage), csi, gatewayCRD),
		change(slices.Concat(gateway, storage, manager), managerSpecs, csi, gatewayCRD, "website/content/_index.md"),
		// Its only consumer needs an OpenShift cluster.
		change(nil, "test/utils/openshift.go"),
		// The path rule for the helper sources matches, but nothing builds or names this file.
		change(nil, "test/utils/testdata/source.go"),
	}
	for pattern, want := range map[string][]string{
		"test/manifests/csi-hostpath/*.yaml": storage, "test/manifests/csi-hostpath/*/*.yaml": storage,
		gatewayDir + "crds/*.yaml": gateway,
	} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatalf("no files match %s: %v", pattern, err)
		}
		for _, file := range files {
			tests = append(tests, change(want, file))
		}
	}
	for _, path := range []string{
		gatewayDir + "README.md", "test/utils/utils_kind_manifest_test.go", "test/utils/deleted_test.go",
		"test/fixtures/cilium/ciliumnetworkpolicies.yaml", "test/fixtures/hardenedcontract/fixtures.go",
		"test/integration/suite_test.go", "test/manifests/argocd/health_test.go",
		"test/integration/testdata/input.yaml", "test/manifests/argocd/testdata/input.yaml",
		"test/utils/testdata/input.yaml", "test/utils/testdata/source_test.go", "test/utils/input.yaml",
	} {
		unrelated := change(nil, path)
		unrelated.noJobs = true
		tests = append(tests, unrelated)
	}
	for i := range len(tests) {
		fork, group := tests[i], tests[i]
		fork.name, fork.fork = "fork "+fork.name, true
		tests = append(tests, fork)
		if len(group.paths) > 1 {
			group.name, group.event = "group "+group.name, eventMergeGroup
			tests = append(tests, group)
		}
	}
	replays := make([]replayCase, len(tests))
	for i, test := range tests {
		replays[i] = test.replayCase
	}
	shellPlans, goPlans := replayPlans(t, replays, shellMatcher), replayPlans(t, replays, goMatcher)
	for i, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := shellPlans[i]
			if !reflect.DeepEqual(plan.Expected, goPlans[i].Expected) || !reflect.DeepEqual(plan.Lanes, goPlans[i].Lanes) {
				t.Error("the matchers produce different plans")
			}
			want := slices.Compact(slices.Sorted(slices.Values(test.want)))
			if !slices.Equal(plan.Expected.E2E.Cases, want) {
				t.Errorf("selected %q, want %q", plan.Expected.E2E.Cases, want)
			}
			planned := slices.Concat(slices.Collect(maps.Values(plannedCases(plan.Lanes)))...)
			for _, id := range want {
				if !slices.Contains(planned, id) {
					t.Errorf("no lane runs %s", id)
				}
			}
			for _, id := range planned {
				if !slices.Contains(all, id) {
					t.Errorf("%s needs a manual environment", id)
				}
			}
			if plan.Expected.Checks["e2e-matrix"] == test.noJobs {
				t.Errorf("E2E selected = %t", !test.noJobs)
			}
		})
	}
}

func TestSpecConsumersFollowSharedCode(t *testing.T) {
	t.Parallel()
	const header = "package e2e\n\nimport . \"github.com/onsi/ginkgo/v2\"\n\n"
	sources := map[string]string{
		"one_test.go":       header + `var _ = Describe("one", func() { direct() })`,
		"two_test.go":       header + `var _ = Describe("two", func() { fixture{}.start() })`,
		"direct.go":         header + `func direct() { indirect() }`,
		"indirect.go":       header + `func indirect() {}`,
		"method.go":         header + "type fixture struct{}\n\nfunc (fixture) start() {}",
		"unused.go":         header + `func unused() {}`,
		"contract_test.go":  "package e2e\n\n" + `func TestContract(t *testing.T) { indirect() }`,
		"setup.go":          header + `func setup() {}`,
		"suite_test.go":     header + `var _ = BeforeSuite(func() { setup() })`,
		"version.go":        header + `func init() {}`,
		"tools/exported.go": "package tools\n\nfunc Exported() {}\n\nfunc direct() {}",
		"named_test.go":     header + `var registration = Describe("named", func() { named() })`,
		"named.go":          header + `func named() {}`,
		"shared.go":         header + `func shared() {}`,
		"quoted_test.go":    header + `var _ = Describe("quoted", func() { shared() })`,
		"raw_test.go": "package e2e\n\nimport . `github.com/onsi/ginkgo/v2`\n\n" +
			"var _ = Describe(`raw`, func() { shared() })",
		"wrapped_test.go": header + "func init() { register() }\n\n" +
			"func register() bool { return Describe(`wrapped`, wrapped) }",
		"wrapped.go":    header + `func wrapped() {}`,
		"hook_test.go":  header + `var hook = BeforeEach(func(ctx context.Context) { hooked() })`,
		"hook.go":       header + `func hooked() {}`,
		"three_test.go": header + `var _ = Describe("three", func() { tools.Exported() })`,
		"four_test.go": header + "import \"" + modulePath + "test/lib\"\n\n" +
			`var _ = Describe("four", func() { lib.Install(); apply(manifests + "/one.yaml") })`,
		"manifests.go":        header + `const manifests = "test/manifests/shared"`,
		"../lib/install.go":   "package lib\n\nimport `" + modulePath + "test/deep`\n\nfunc Install() { deep.Apply() }",
		"../lib/lib_test.go":  "package lib\n\n" + `const unit = "test/manifests/unit.yaml"`,
		"../deep/apply.go":    "package deep\n\n" + `func Apply() { run("kubectl apply -f ./test/manifests/deep.yaml") }`,
		"../deep/template.go": "package deep\n\n" + `func Apply2() { Apply(); run(Sprintf("test/manifests/v%s/a.yaml", v)) }`,
		"../other/other.go":   "package other\n\n" + `func Other() { run("test/manifests/other.yaml") }`,
		// Every spec uses the same fixture. Only one of them names it in a single string.
		"plain_test.go": header + `var _ = Describe("plain", func() { apply("test/manifests/crds/v1/a.yaml") })`,
		"join_test.go": header +
			`var _ = Describe("join", func() { apply(localpath.Join(root, "test", "manifests", "crds", version)) })`,
		"nested_test.go": header + `var _ = Describe("nested", func() {
			apply("-f " + path.Join("test", path.Join("e2e", "..", "manifests"), "crds") + "/v1/" + name())
		})`,
		"generated_test.go": header + "import \"" + modulePath + "test/lib/testdata/generated\"\n\n" +
			`var _ = Describe("generated", func() { generated.Use() })`,
		"embed_test.go": header + `var _ = Describe("embed", func() { apply(lib.Embedded) })`,
		"../lib/embed.go": "package lib\n\nimport \"embed\"\n\n" +
			"//go:embed testdata/one.yaml \"all:data/v*.json\"\nvar Embedded embed.FS\n\n" +
			"//go:embed held.yaml\nvar unused string",
		"../lib/testdata/generated/use.go": "package generated\n\n//go:embed held.yaml\nvar held string\n\n" +
			"func Use() { apply(held); run(\"test/lib/testdata/generated/named.yaml\") }",
		"added_test.go": header +
			`var _ = Describe("added", func() { apply(("test" + "/manifests/") + "crds/v1") })`,
	}
	for _, test := range []struct {
		name, extra, content string
		changed, want        []string
		uncertain            bool
	}{
		{name: "spec", changed: []string{"one_test.go"}, want: []string{"one_test.go"}},
		{name: "indirect helper", changed: []string{"indirect.go"}, want: []string{"one_test.go"}},
		{name: "method", changed: []string{"method.go"}, want: []string{"two_test.go"}},
		{name: "two files", changed: []string{"direct.go", "method.go"}, want: []string{"one_test.go", "two_test.go"}},
		{name: "other package", changed: []string{"tools/exported.go"}, want: []string{"three_test.go"}},
		{name: "named registration", changed: []string{"named_test.go"}, want: []string{"named_test.go"}},
		{name: "helper of a named registration", changed: []string{"named.go"}, want: []string{"named_test.go"}},
		{name: "raw import path", changed: []string{"shared.go"}, want: []string{"quoted_test.go", "raw_test.go"}},
		{name: "wrapped registration", changed: []string{"wrapped.go"}, want: []string{"wrapped_test.go"}, uncertain: true},
		{name: "named hook", changed: []string{"hook.go"}, uncertain: true},
		{name: "fixture test", changed: []string{"contract_test.go"}},
		{name: "suite hook", changed: []string{"setup.go"}, uncertain: true},
		{name: "init", changed: []string{"version.go"}, uncertain: true},
		{name: "unused helper", changed: []string{"unused.go"}, uncertain: true},
		{name: "deleted", changed: []string{"gone_test.go"}, uncertain: true},
		{name: "data file", extra: "data.yaml", changed: []string{"data.yaml"}, uncertain: true},
		{name: "other test package", changed: []string{"../lib/install.go"}, want: []string{"four_test.go"}},
		{name: "indirect test package", changed: []string{"../deep/apply.go"}, want: []string{"four_test.go"}},
		{name: "deleted from a test package", changed: []string{"../lib/gone.go"}, uncertain: true},
		// The fixtures do not exist, so these cases also cover deleted and renamed files.
		{name: "fixture in a command", changed: []string{"../manifests/deep.yaml"}, want: []string{"four_test.go"}},
		{name: "fixture in a directory", changed: []string{"../manifests/shared/one.yaml"}, want: []string{"four_test.go"}},
		{name: "fixture without a consumer", changed: []string{"../manifests/v2/a.yaml"}, uncertain: true},
		{name: "fixture of a Go test", changed: []string{"../manifests/unit.yaml"}},
		{name: "composed fixture path", changed: []string{"../manifests/crds/v1/a.yaml"},
			want: []string{"added_test.go", "join_test.go", "nested_test.go", "plain_test.go"}},
		{name: "sibling of a composed path", changed: []string{"../manifests/crds.yaml"}},
		{name: "routed fixture without a reader", changed: []string{"../manifests/routed/a.yaml"}, uncertain: true},
		{name: "routed testdata without a reader", changed: []string{"../manifests/routed/testdata/a.yaml"}, uncertain: true},
		{name: "routed Go testdata without a reader", changed: []string{"../manifests/routed/testdata/a.go"}},
		{name: "embedded testdata", changed: []string{"../lib/testdata/one.yaml"}, want: []string{"embed_test.go"}},
		{name: "embedded directory", changed: []string{"../lib/data/v2.json"}, want: []string{"embed_test.go"}},
		{name: "unread testdata of a test package", changed: []string{"../lib/testdata/two.yaml", "../lib/data/two.json"}},
		{name: "imported testdata package", changed: []string{"../lib/testdata/generated/use.go"},
			want: []string{"generated_test.go"}},
		{name: "unread files beside imported code",
			changed: []string{"../lib/data.yaml", "../lib/notes.txt", "../lib/testdata/generated/data.yaml"}},
		{name: "embedded beside imported code", changed: []string{"../lib/testdata/generated/held.yaml"},
			want: []string{"generated_test.go"}},
		{name: "named beside imported code", changed: []string{"../lib/testdata/generated/named.yaml"},
			want: []string{"generated_test.go"}},
		{name: "read by an unused helper beside imported code", changed: []string{"../lib/held.yaml"}, uncertain: true},
		{name: "routed file beside imported code", changed: []string{"../lib/routed.yaml"}, uncertain: true},
		{name: "source deleted from an imported testdata package",
			changed: []string{"../lib/testdata/generated/gone.go"}, uncertain: true},
		{name: "unused test package", changed: []string{"../other/other.go", "../manifests/other.yaml"}},
		{name: "invalid source", extra: "broken.go", content: "package", changed: []string{"one_test.go"},
			want: []string{"one_test.go"}, uncertain: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for name, source := range sources {
				writeFile(t, filepath.Join(root, e2eSources, name), source)
			}
			if test.extra != "" {
				writeFile(t, filepath.Join(root, e2eSources, test.extra), test.content)
			}
			var changed []string
			for _, name := range test.changed {
				changed = append(changed, filepath.Join(e2eSources, name))
			}
			consumers, err := specConsumers(root, changed, func(path string) bool {
				return strings.HasPrefix(path, "test/manifests/routed/") || path == "test/lib/routed.yaml"
			})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			uncertain := false
			for _, found := range consumers {
				uncertain = uncertain || found.uncertain
				for file := range found.specs {
					got = append(got, strings.TrimPrefix(file, e2eSources))
				}
			}
			slices.Sort(got)
			got = slices.Compact(got)
			if uncertain != test.uncertain || !slices.Equal(got, test.want) {
				t.Errorf("consumers = %q, uncertain = %t; want %q, %t", got, uncertain, test.want, test.uncertain)
			}
		})
	}
}

// An embedded file selects the users of the variable that holds it.
func TestSpecConsumersFollowEmbeddedFiles(t *testing.T) {
	t.Parallel()
	const spec = "package e2e\n\nimport (\n\t. \"github.com/onsi/ginkgo/v2\"\n\t\"" + modulePath +
		"test/readers\"\n)\n\nvar _ = Describe(\"data\", func() { apply(readers.%s) })\n"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, e2eSources, "data_test.go"), fmt.Sprintf(spec, "Data"))
	writeFile(t, filepath.Join(root, e2eSources, "other_test.go"), fmt.Sprintf(spec, "Other"))
	reader := filepath.Join(root, "test/readers/readers.go")
	for _, test := range []struct {
		directive     string
		item, sibling bool
	}{
		{`//go:embed testdata/item.yaml`, true, false},
		{`//go:embed testdata/*.yaml`, true, true},
		{`//go:embed testdata`, true, true},
		{`//go:embed */item.yaml`, true, false},
		{`//go:embed all:*/item.yaml`, true, false},
		{`//go:embed "*/item.yaml"`, true, false},
		{"//go:embed `all:*/item.yaml`", true, false},
		{`//go:embed ?estdata/*.yaml`, true, true},
		{`//go:embed [st]estdata/item.yaml`, true, false},
		{`//go:embed *`, true, true},
		{"//go:embed\ttestdata/none.yaml  \"testdata/item.yaml\"", true, false},
		{"//go:embed testdata/item.yaml\n\n// Other comments can follow.\n", true, false},
		// Another variable holds the file.
		{"var (\n\tUnused int\n\t//go:embed testdata/item.yaml\n\tGrouped embed.FS\n)\n", false, false},
		{`//go:embed *.yaml`, false, false},
		{`//go:embed testdata/[`, true, true}, // Go rejects this pattern.
		{`// go:embed testdata/item.yaml`, false, false},
		{`//go:embedded testdata/item.yaml`, false, false},
	} {
		writeFile(t, reader, "package readers\n\nimport \"embed\"\n\nvar Before, Other int\n\n"+test.directive+
			"\nvar Data embed.FS\n")
		for name, want := range map[string]bool{"item.yaml": test.item, "two.yaml": test.sibling} {
			changed := "test/readers/testdata/" + name
			found, err := specConsumers(root, []string{changed}, func(string) bool { return false })
			if err != nil {
				t.Fatal(err)
			}
			specs := found[changed].specs
			if len(specs) != map[bool]int{true: 1}[want] || specs[e2eSources+"data_test.go"] != want {
				t.Errorf("%s: %s selects %v, want %t", test.directive, name, specs, want)
			}
		}
	}
}

// However E2E code writes the path of a fixture, a change to the fixture keeps its scenarios.
func TestFixturePathFormsKeepTheirCases(t *testing.T) {
	t.Parallel()
	const literal = `"test/manifests/gateway-api/v1.5.1/crds"`
	dir := editableSpecs(t)
	helper := filepath.Join(dir, "test/e2e/framework/framework.go")
	source, err := os.ReadFile(helper)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(source), literal) != 2 {
		t.Fatalf("%s no longer names the Gateway API CRDs twice", helper)
	}
	gateway := slices.Sorted(slices.Values(catalogIDs(t, "test/e2e/Upgrade_Gateway_test.go")))
	manual := catalogIDs(t, "test/e2e/Platform_OpenShift_test.go", "test/e2e/restore_cross_cluster_test.go")
	all := slices.Sorted(slices.Values(slices.DeleteFunc(catalogIDs(t), func(id string) bool {
		return slices.Contains(manual, id)
	})))
	selected := func(expression, fixture string) ([]string, error) {
		writeFile(t, helper, strings.ReplaceAll(string(source), literal, expression))
		plan := checkPlan{Checks: map[string]bool{"e2e-matrix": true}}
		plan.E2E.Scopes = map[string]bool{}
		err := plan.selectChangedCases(dir, []string{fixture}, goMatcher)
		return plan.E2E.Cases, err
	}
	const crd = "test/manifests/gateway-api/v1.5.1/crds/gateway.networking.k8s.io_gateways.yaml"
	for expression, want := range map[string][]string{
		literal: gateway,
		`path.Join("test", "manifests", "gateway-api", "v1.5.1", "crds")`:     gateway,
		`filepath.Join("test", "manifests", "gateway-api", "v1.5.1", "crds")`: gateway,
		`localfp.Join("test", "manifests", "gateway-api", "v1.5.1", "crds")`:  gateway,
		`filepath.Join("test", "manifests", "gateway-api", version, "crds")`:  gateway,
		`"test" + "/manifests/gateway-api/v1.5.1/crds"`:                       gateway,
		// No expression shows that this code reads a fixture.
		`filepath.Join(testDir, "manifests", "gateway-api", version, "crds")`: all,
	} {
		if got, err := selected(expression, crd); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s selects %d scenarios, want %d: %v", expression, len(got), len(want), err)
		}
	}
	// A fixture without a path rule must fail, or its scenarios would not run.
	const unrouted = "test/manifests/new-api/v1/crds/a.yaml"
	_, err = selected(`filepath.Join("test", "manifests", "new-api", version, "crds")`, unrouted)
	if err == nil || !strings.Contains(err.Error(), fixturePaths) || !strings.Contains(err.Error(), unrouted) {
		t.Errorf("the missing path rule is not explained: %v", err)
	}
}

// Go tests own most testdata directories, but a scenario can read a file there like any other fixture. A
// fixture without a path rule must fail whatever else selects E2E, or a later change to it alone would.
func TestExternalFixturesNeedPathRules(t *testing.T) {
	t.Parallel()
	const (
		admission = "test/manifests/admission/input.yaml"
		crd       = "test/manifests/gateway-api/v1.5.1/crds/gateway.networking.k8s.io_gateways.yaml"
		manual    = "test/manifests/manual/input.yaml"
	)
	read := []string{"test/manifests/example/input.yaml", "test/manifests/example/testdata/input.yaml",
		"test/utils/testdata/input.yaml"}
	dir := editableSpecs(t)
	copySelector(t, dir)
	for file, paths := range map[string][]string{
		managerSpecs: append([]string{admission}, read...), "test/e2e/Platform_OpenShift_test.go": {manual},
	} {
		source, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			source = append(source, "\nvar _ = Describe(\"data\", func() { readFile(\"../../"+path+"\") })\n"...)
		}
		writeFile(t, filepath.Join(dir, file), string(source))
	}
	selected := func(full bool, paths ...string) ([]string, error) {
		plan := checkPlan{Checks: map[string]bool{"e2e-matrix": true}}
		plan.E2E = e2eSelection{Full: full, Scopes: map[string]bool{}, Cases: []string{}}
		err := plan.selectChangedCases(dir, paths, shellMatcher)
		return plan.E2E.Cases, err
	}
	want := slices.Sorted(slices.Values(catalogIDs(t, managerSpecs)))
	for _, path := range read {
		for _, paths := range [][]string{{path}, {path, managerSpecs}, {managerSpecs, path}, {crd, path}} {
			for _, full := range []bool{false, true} {
				_, err := selected(full, paths...)
				if err == nil || !strings.Contains(err.Error(), fixturePaths) || !strings.Contains(err.Error(), path) ||
					strings.Contains(err.Error(), crd) || strings.Contains(err.Error(), managerSpecs) {
					t.Errorf("full = %t: %q does not report only the missing rule: %v", full, paths, err)
				}
			}
		}
	}
	unread := []string{"test/manifests/example/testdata/unread.yaml", "test/utils/testdata/unread.yaml",
		"test/utils/unread.yaml", "test/manifests/\xff.yaml", "internal/\xff.go"}
	for _, test := range []struct{ paths, want []string }{
		{unread, []string{}},
		{[]string{manual}, []string{}}, // Its scenarios stay opt-in.
		{[]string{admission}, want},    // Another rule selects E2E for this directory.
		{append(unread, managerSpecs), want},
	} {
		if got, err := selected(false, test.paths...); err != nil || !slices.Equal(got, test.want) {
			t.Errorf("%q select %q, want %q: %v", test.paths, got, test.want, err)
		}
		if got, err := selected(true, test.paths...); err != nil || len(got) != 0 {
			t.Errorf("%q add %q to the full selection: %v", test.paths, got, err)
		}
	}

	rules := filepath.Join(dir, fixturePaths)
	patterns, err := os.ReadFile(rules)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, rules, string(patterns)+"^test/(manifests/example|utils)/(testdata/)?input\\.yaml$\n")
	base := commitFixture(t, dir)
	for _, path := range read {
		writeFile(t, filepath.Join(dir, path), "changed: true\n")
	}
	for _, matcher := range []string{shellMatcher, goMatcher} {
		for _, fork := range []string{routingFalse, routingTrue} {
			plan := makePlan(t, dir, base, "CI_PLAN_MATCHER="+matcher, "CI_PLAN_FORK="+fork)
			if !slices.Equal(plan.Expected.E2E.Cases, want) ||
				!slices.Contains(plannedCases(plan.Lanes)["core"], outageCase) {
				t.Errorf("%s matcher, fork = %s: selected %q, want %q", matcher, fork, plan.Expected.E2E.Cases, want)
			}
		}
	}
	if _, err := selected(true, read...); err != nil {
		t.Errorf("a full selection rejects fixtures with a rule: %v", err)
	}
}

// editableSpecs replaces the shared test links so a fixture can change its own specs and helpers.
func editableSpecs(t *testing.T) string {
	t.Helper()
	dir := previewRepo(t)
	for _, name := range []string{"test/e2e", "test/utils"} {
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(path, os.DirFS(filepath.Join(repoRoot, name))); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// workflowPlan runs the workflow's own routing, planning and matrix steps for a pull request, so a missing input
// fails here.
func workflowPlan(t *testing.T, dir, base, head string, fork bool) (checkPlan, []previewLane, error) {
	t.Helper()
	const target = "target/operator"
	source := map[bool]string{false: target, true: "contributor/operator"}[fork]
	temp := t.TempDir()
	event, output := filepath.Join(temp, "event.json"), filepath.Join(temp, "output")
	if err := writeJSON(event, prEvent(source)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, output, "")
	env := append(os.Environ(), "EVENT_NAME="+eventPullRequest, "GITHUB_EVENT_NAME="+eventPullRequest,
		"GITHUB_EVENT_PATH="+event, "GITHUB_OUTPUT="+output, "GITHUB_REF=refs/pull/1/merge",
		"GITHUB_REPOSITORY="+target, "GITHUB_SHA="+head, "GITHUB_STEP_SUMMARY="+filepath.Join(temp, "summary"),
		"GOFLAGS="+trimmedBuild, "PR_BASE_SHA="+base, "PR_HEAD_SHA="+head)
	artifacts := filepath.Join(dir, "artifacts")
	defer func() { _ = os.RemoveAll(artifacts) }()
	jobs := readChannelWorkflow(t, "../../../.github/workflows/ci.yml").Jobs
	for _, step := range []struct{ job, id string }{{"changes", "diff"}, {"changes", "plan"}, {"e2e-matrix", "plan"}} {
		script := ""
		for _, candidate := range jobs[step.job].Steps {
			if candidate.ID == step.id {
				script = candidate.Run
			}
		}
		if script == "" {
			t.Fatalf("the workflow has no %s step %s", step.job, step.id)
		}
		routing, err := json.Marshal(readOutputs(t, output))
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir, cmd.Env = dir, append(env, "ROUTING_JSON="+string(routing))
		if log, err := cmd.CombinedOutput(); err != nil {
			return checkPlan{}, nil, fmt.Errorf("%s step %s: %w\n%s", step.job, step.id, err, log)
		}
	}
	var recorded checkPlan
	var matrix struct {
		Include []previewLane `json:"include"`
	}
	if err := readJSON(filepath.Join(artifacts, "ci-routing/expected-checks.json"), &recorded); err != nil {
		t.Fatal(err)
	}
	if err := readJSON(filepath.Join(artifacts, "e2e-plan/matrix.json"), &matrix); err != nil {
		t.Fatal(err)
	}
	return recorded, matrix.Include, nil
}

// changeSpec edits the manager scenarios below dir.
func changeSpec(t *testing.T, dir, added string) {
	t.Helper()
	spec := filepath.Join(dir, managerSpecs)
	data, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, spec, string(data)+"\n"+added+"\n")
}

func TestWorkflowPlansChangedCases(t *testing.T) {
	t.Parallel()
	dir := editableSpecs(t)
	base := commitFixture(t, dir)
	changeSpec(t, dir, "// Changed.")
	head := commitFixture(t, dir)
	for _, fork := range []bool{false, true} {
		recorded, lanes, err := workflowPlan(t, dir, base, head, fork)
		if err != nil {
			t.Fatal(err)
		}
		if recorded.Checks["fork-e2e"] != fork || recorded.Checks["build-e2e-image-artifacts"] != fork {
			t.Errorf("fork = %t selects the wrong image transport", fork)
		}
		if !slices.Contains(plannedCases(lanes)["core"], outageCase) {
			t.Errorf("fork = %t: the workflow matrix lacks %s", fork, outageCase)
		}
		preview := makePlan(t, dir, base, "CI_PLAN_MODE=committed", fmt.Sprintf("CI_PLAN_FORK=%t", fork))
		if !reflect.DeepEqual(preview.Expected, recorded) || !reflect.DeepEqual(preview.Lanes, lanes) {
			t.Errorf("fork = %t: the preview differs from the workflow", fork)
		}
	}
}

// Changed cases use the matcher of their plan, so an advisory Go rule cannot block or hide anything in CI.
func TestChangedCasesUseTheMatcherOfTheirPlan(t *testing.T) {
	t.Parallel()
	const (
		fixture  = "test/extra/input.yaml"
		grepOnly = `^(x)\1$` + "\n" // Valid for grep, unsupported by Go.
		e2eRule  = "|test/e2e/|Dockerfile"
	)
	want := slices.Sorted(slices.Values(catalogIDs(t, managerSpecs)))
	for _, test := range []struct {
		name, rules, old, new string // Replaces old, or adds new if old is empty.
		changed               []string
		missing               string
		shellPasses, goPasses bool
	}{
		{name: "general rule that Go rejects", rules: sealPaths, new: grepOnly, shellPasses: true},
		{name: "fixture rule that Go rejects", rules: fixturePaths, new: "^test/extra/\n" + grepOnly,
			changed: []string{fixture}, shellPasses: true},
		{name: "rule that only the shell has", rules: "hack/ci/route-paths.sh", old: e2eRule,
			new: "|test/e2e/|test/extra/|Dockerfile", changed: []string{fixture}, missing: fixture, shellPasses: true},
		{name: "rule that only Go has", rules: "hack/ci/route-paths.sh", old: e2eRule, new: "|Dockerfile",
			changed: []string{"internal/other.go"}, missing: managerSpecs, goPasses: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := editableSpecs(t)
			copySelector(t, dir)
			rules := filepath.Join(dir, test.rules)
			data, err := os.ReadFile(rules)
			if err != nil {
				t.Fatal(err)
			}
			if test.old != "" && strings.Count(string(data), test.old) != 1 {
				t.Fatalf("%s no longer contains %q once", test.rules, test.old)
			}
			if test.old == "" {
				writeFile(t, rules, string(data)+test.new)
			} else {
				writeFile(t, rules, strings.Replace(string(data), test.old, test.new, 1))
			}
			base := commitFixture(t, dir)
			changeSpec(t, dir, `var _ = Describe("data", func() { readFile("../../`+fixture+`") })`)
			for _, path := range test.changed {
				writeFile(t, filepath.Join(dir, path), "changed\n")
			}
			head := commitFixture(t, dir)

			check := func(source string, passes bool, plan checkPlan, lanes []previewLane, err error) {
				t.Helper()
				switch {
				case !passes && (err == nil || !strings.Contains(err.Error(), test.missing)):
					t.Errorf("%s does not report %q: %v", source, test.missing, err)
				case passes && err != nil:
					t.Errorf("%s: %v", source, err)
				case passes && (!slices.Equal(plan.E2E.Cases, want) || !slices.Contains(plannedCases(lanes)["core"], outageCase)):
					t.Errorf("%s selects %q, want %q", source, plan.E2E.Cases, want)
				}
			}
			recorded, lanes, err := workflowPlan(t, dir, base, head, false)
			check("the workflow", test.shellPasses, recorded, lanes, err)
			for matcher, passes := range map[string]bool{shellMatcher: test.shellPasses, goMatcher: test.goPasses} {
				plan, err := tryPlan(dir, base, "CI_PLAN_MODE=committed", "CI_PLAN_MATCHER="+matcher)
				check("the "+matcher+" preview", passes, plan.Expected, plan.Lanes, err)
			}
		})
	}
}

func TestPreviewSelectsRenamedAndNewSpecs(t *testing.T) {
	t.Parallel()
	dir := editableSpecs(t)
	base := commitFixture(t, dir)
	renamed := filepath.Join(dir, "test/e2e/Manager Renamed_test.go")
	catalog := filepath.Join(dir, "test/e2e/catalog/cases.json")
	data, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, managerSpecs), renamed); err != nil {
		t.Fatal(err)
	}
	writeFile(t, catalog, strings.ReplaceAll(string(data), managerSpecs, "test/e2e/Manager Renamed_test.go"))
	manifest := filepath.Join(dir, "test/e2e/suites.yaml")
	if data, err = os.ReadFile(manifest); err != nil {
		t.Fatal(err)
	}
	writeFile(t, manifest, strings.ReplaceAll(string(data), managerSpecs, "test/e2e/Manager Renamed_test.go"))
	for _, state := range []string{"untracked", "staged"} {
		plan := makePlan(t, dir, base)
		if !slices.Contains(plan.Paths, managerSpecs) || !slices.Contains(plan.Expected.E2E.Cases, outageCase) ||
			!slices.Contains(plannedCases(plan.Lanes)["core"], outageCase) {
			t.Errorf("%s rename lost the changed scenario: %+v", state, plan.Expected.E2E)
		}
		gitCommand(t, dir, "add", "--all")
	}
	added := commitFixture(t, dir)
	// Until the catalog lists a new spec, its scenarios and lane are unknown.
	writeFile(t, filepath.Join(dir, "test/e2e/New_test.go"),
		"package e2e\n\nimport . \"github.com/onsi/ginkgo/v2\"\n\nvar fresh = Describe(\"new\", func() {})\n")
	if plan := makePlan(t, dir, added); !slices.Contains(plan.Expected.E2E.Cases, "dr-azure-retention") {
		t.Errorf("a spec missing from the catalog did not select every scenario: %+v", plan.Expected.E2E)
	}
}

// The catalog finds these scenarios whatever variable holds the registration, so CI must too.
func TestPreviewSelectsNamedRegistration(t *testing.T) {
	t.Parallel()
	dir := editableSpecs(t)
	base := commitFixture(t, dir)
	spec := filepath.Join(dir, managerSpecs)
	data, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	named := strings.Replace(string(data), "var _ = Describe(", "var managerResilienceRegistration = Describe(", 1)
	if named == string(data) {
		t.Fatal("the manager outage test no longer uses a blank registration")
	}
	writeFile(t, spec, named)
	want := slices.Sorted(slices.Values(catalogIDs(t, managerSpecs)))
	for _, matcher := range []string{shellMatcher, goMatcher} {
		plan := makePlan(t, dir, base, "CI_PLAN_MATCHER="+matcher)
		if !slices.Equal(plan.Expected.E2E.Cases, want) ||
			!slices.Contains(plannedCases(plan.Lanes)["core"], outageCase) {
			t.Errorf("the %s matcher does not run the changed scenario: %+v", matcher, plan.Expected.E2E)
		}
	}
}
