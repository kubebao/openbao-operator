package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	accessPaths    = "hack/ci/e2e-access-paths.txt"
	backupPaths    = "hack/ci/e2e-backup-paths.txt"
	executionPaths = "hack/ci/e2e-execution-paths.txt"
	fixturePaths   = "hack/ci/e2e-fixture-paths.txt"
	hardenedPaths  = "hack/ci/e2e-hardened-paths.txt"
	lifecyclePaths = "hack/ci/e2e-lifecycle-paths.txt"
	sealPaths      = "hack/ci/e2e-seal-paths.txt"
	selectionPaths = "hack/ci/e2e-selection-paths.txt"
)

// routeRule selects a routing output when any pattern matches a changed path.
type routeRule struct {
	patterns []string
	files    []string
}

// semgrepFixtures need the security job, which tests the rules. They cannot change a shipped dependency.
const semgrepFixtures = ".semgrep/tests/"

// securityPatterns select the security scan and, except for semgrepFixtures, the license check.
var securityPatterns = []string{
	`^(internal/|cmd/|api/|config/|charts/|Dockerfile(\..*)?$|test/e2e/images/|website/assets/js/)`,
	`^hack/(ci/|tools/|security/osv/|dev/tool-versions\.env$)`,
	`^(go\.(mod|sum)$|vendor/|osv-scanner\.toml$|Makefile|mk/)`,
	`^\.github/((workflows|actions|scripts)/|(dependabot|dependency-review-config)\.yml$)`,
	`^(\.semgrep/|\.(semgrepignore|govulnignore)$|\.trivyignore|\.trivy\.yaml)`,
}

// routeRules must select the same outputs as hack/ci/route-paths.sh, which drives CI.
// Both matchers read the shared pattern files. Update both when an inline pattern changes.
var routeRules = map[string]routeRule{
	"chart": {patterns: []string{
		`^(charts/openbao-operator/|config/(crd|policy|rbac)/|hack/helm(chart|values)/|hack/tools/edge_chart/)`,
		`^hack/ci/(test-edge-chart|test-publish-edge-chart|publish-edge-chart|helm-e2e-smoke)\.sh$`,
		`^hack/dev/tool-versions\.env$`,
	}},
	"workflow": {files: []string{executionPaths, selectionPaths}, patterns: []string{
		`^\.github/((workflows|actions|scripts)/|actionlint\.yaml$)`,
		`^hack/(tools/ci_(checks|report)/|dev/tool-versions\.env$|ci/)`,
	}},
	"toolchain": {patterns: []string{
		`^(devenv\.(nix|yaml|lock)$|\.hugo-version$|go\.mod$|Makefile|mk/)`,
		`^hack/dev/((install-ast-grep|verify-devenv)\.sh$|tool-versions\.env$)`,
	}},
	"docs": {patterns: []string{
		`^(\.hugo-version$|website/|release-notes/|hack/docs/|\.github/actions/docs-build/)`,
		`^(CHANGELOG|README|CONTRIBUTING)\.md`,
	}},
	"go_quality": {patterns: []string{
		`^(internal/|cmd/|api/|config/|test/|website/generated/api-reference\.md)`,
		`^(go\.(mod|sum)$|vendor/|Makefile|mk/|\.golangci\.yml|osv-scanner\.toml$)`,
		`^hack/(ci/|security/osv/|perfcheck/|dev/install-ast-grep\.sh|tools/|helm(chart|values)/|boilerplate\.go\.txt)`,
	}},
	"ast_grep": {patterns: []string{
		`^\.ast-grep/(sgconfig\.yml$|policy/architecture-boundaries\.yml$|rules/|tests/)`,
	}},
	"api_contract": {patterns: []string{
		`^(api/|config/crd/|test/manifests/apicontract/|go\.(mod|sum)$|vendor/|Makefile$|mk/)`,
		`^hack/(ci/route-paths\.sh$|tools/(api_inventory|crd_compatibility)/)`,
		`^\.github/(workflows/(ci|release|release-candidate)\.yml|actions/setup-repo-tools/)`,
	}},
	"go_toolchain": {patterns: []string{
		`^(Dockerfile(\..*)?|go\.mod$|Makefile|mk/)`,
		`^(hack/ci/verify-go-toolchain-sync\.sh|\.github/workflows/ci\.yml)`,
	}},
	"go_tests": {files: []string{accessPaths}, patterns: []string{
		`^(internal/|cmd/|api/|config/|go\.(mod|sum)$|vendor/|Makefile|mk/)`,
		`^hack/(perfcheck/|tools/|helm(chart|values)/)`,
		`^test/(integration/|unit/|perf/|manifests/|e2e/.*_contract_test\.go$)`,
		`^website/content/docs/configure/argocd-health\.md$`,
	}},
	"config_compat": {patterns: []string{
		`^(api/|internal/adapter/config/|internal/port/openbao/|internal/service/infra/)`,
		`^internal/(app|controller)/openbaocluster/`,
		`^(go\.(mod|sum)$|vendor/|Makefile$|mk/|hack/ci/openbao-config-compat(\.sh$|/)|hack/tools/openbao/)`,
		`^test/manifests/apicontract/config_compat_workflows_test\.go$`,
		`^\.github/(workflows/(ci|nightly)\.yml$|actions/(run-openbao-config-compat|setup-repo-tools)/)`,
	}},
	"security_scan":       {patterns: securityPatterns},
	"dependency_licenses": {patterns: securityPatterns},
	"security_image": {patterns: []string{
		`^(internal/|cmd/|api/.*\.go$|go\.(mod|sum)$|vendor/|Dockerfile(\..*)?$|\.dockerignore)`,
		`^(hack/dev/tool-versions\.env$|Makefile|mk/|\.github/workflows/ci\.yml|\.trivyignore)`,
		`^\.github/actions/(setup-trivy/|setup-docker-mirror/action\.yml$)`,
	}},
	"fuzz": {patterns: []string{
		`^(internal/|cmd/|go\.(mod|sum)$|hack/ci/fuzz\.sh|mk/|Makefile|\.github/workflows/(ci|nightly)\.yml)`,
	}},
	"e2e": {files: []string{accessPaths, executionPaths, fixturePaths, selectionPaths}, patterns: []string{
		`^config/(prometheus|victoriametrics)/.*\.ya?ml$`,
		`^(internal/|cmd/|api/|test/e2e/|Dockerfile(\..*)?$|hack/ci/|hack/dev/tool-versions\.env$)`,
		`^(go\.(mod|sum)$|vendor/|Makefile|mk/)`,
	}},
	"operator_upgrade_e2e": {patterns: []string{
		`^(api/stability/v1alpha1\.yaml|charts/openbao-operator/|cmd/api-migration/|release-notes/)`,
		`^test/(e2e/suites\.yaml|fixtures/(api-migration|operator-upgrade)/)`,
		`^hack/ci/(operator-upgrade[^/]*|test-operator-upgrade[^/]*|test_e2e_operator_upgrade[^/]*)$`,
		`^(Dockerfile(\.init)?$|hack/dev/tool-versions\.env$|Makefile|mk/)`,
	}},
	"e2e_backup": {files: []string{backupPaths, lifecyclePaths, executionPaths, selectionPaths}, patterns: []string{
		`^(internal/service/(backup|restore)/|internal/adapter/(storage|storageenv)/|cmd/bao-backup/)`,
		`^test/e2e/(e2e_suite_test\.go|framework/.*|helpers/.*|backup_restore_test\.go|backup_observation\.go)`,
		`^test/e2e/(restore_minimal_test\.go|restore_minimal_helpers\.go|suites\.yaml)`,
		`^(hack/tools/e2e_(manifest|plan)/|go\.(mod|sum)$|vendor/|Dockerfile\.backup$|Makefile|mk/)`,
	}},
	"e2e_upgrade": {files: []string{lifecyclePaths, executionPaths, selectionPaths}, patterns: []string{
		`^(internal/service/upgrade/|cmd/bao-upgrade/|Makefile|mk/)`,
		`^(cmd/controller/check_upgrade\.go$|internal/app/openbaocluster/check_upgrade\.go$)`,
		`^(Dockerfile\.upgrade$|hack/ci/Dockerfile\.fast\.upgrade$|internal/platform/constants/upgrade[^/]*$)`,
		`^internal/service/(identity/|workload/(handoff|statefulset_builder[^/]*|voter_publication[^/]*)\.go$)`,
		`^api/v1alpha1/openbaocluster_workload_types\.go$`,
		`^config/policy/openbao-restrict-workload-pod-registration(-binding)?\.yaml$`,
		`^charts/openbao-operator/templates/admission/workload-pod-registration\.yaml$`,
		`^internal/port/workload/(upgrade_compatibility|revision|strategy|topology|voter_rollout)\.go$`,
		`^test/e2e/(framework/|helpers/|upgradeversions/versions\.go$)`,
		`^test/e2e/(e2e_suite_test|e2e_versions|operator_helpers|pod_finalizer_test|Upgrade_[^/]*_test)\.go$`,
		`^test/e2e/upgrade_(gateway|operation_lock|rolling_execution|snapshot|strategies|version_boundary)_test\.go$`,
		`^test/e2e/(upgrade_fixture|upgrade_probe_observation_test)\.go$`,
	}},
	"e2e_hardened_extended": {files: []string{hardenedPaths}},
	"e2e_hardened": {files: []string{accessPaths, hardenedPaths, executionPaths, selectionPaths}, patterns: []string{
		`^(test/e2e/GitOps_Contract_test\.go|Makefile|mk/)`,
	}},
	"e2e_seal": {files: []string{sealPaths, executionPaths, selectionPaths}},
}

type routeMatchers map[string]*regexp.Regexp

// loadRoutes compiles the rules and reads their pattern files below root.
func loadRoutes(root string) (routeMatchers, error) {
	matchers := make(routeMatchers, len(routeRules))
	for key, rule := range routeRules {
		matcher, err := rule.compile(root)
		if err != nil {
			return nil, fmt.Errorf("compile %s routing: %w", key, err)
		}
		matchers[key] = matcher
	}
	return matchers, nil
}

// route returns every path routing output and the paths that select none of them.
func (m routeMatchers) route(paths []string) (map[string]string, []string) {
	routes := make(map[string]string, len(m))
	for key := range m {
		routes[key] = routingFalse
	}
	var unrouted []string
	for _, path := range paths {
		routed := false
		for key, matcher := range m {
			if key == "dependency_licenses" && strings.HasPrefix(path, semgrepFixtures) {
				continue
			}
			if matcher.MatchString(path) {
				routes[key], routed = routingTrue, true
			}
		}
		if !routed {
			unrouted = append(unrouted, path)
		}
	}
	return routes, unrouted
}

// selectsE2E reports whether any routing output selects E2E lanes.
func selectsE2E(routes map[string]string) bool {
	for key, value := range routes {
		if (key == "e2e" || strings.HasPrefix(key, "e2e_")) && value == routingTrue {
			return true
		}
	}
	return false
}

// matchRoutes returns the path routing outputs of the given matcher.
func matchRoutes(root string, paths []string, matcher string) (map[string]string, error) {
	if matcher == shellMatcher {
		return selectorRouting(root, paths)
	}
	routes, _, err := routePaths(root, paths)
	return routes, err
}

// matchFixtures returns the paths that match a rule in fixturePaths.
func matchFixtures(root string, paths []string, matcher string) ([]string, error) {
	if matcher == shellMatcher {
		return selectorFixtures(root, paths)
	}
	rule, err := routeRule{files: []string{fixturePaths}}.compile(root)
	if err != nil {
		return nil, fmt.Errorf("compile fixture paths: %w", err)
	}
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return !rule.MatchString(path) }), nil
}

func routePaths(root string, paths []string) (map[string]string, []string, error) {
	matchers, err := loadRoutes(root)
	if err != nil {
		return nil, nil, err
	}
	routes, unrouted := matchers.route(paths)
	return routes, unrouted, nil
}

// compile treats a newline in a path as an ordinary character, as GNU grep -z does.
func (r routeRule) compile(root string) (*regexp.Regexp, error) {
	patterns := slices.Clone(r.patterns)
	for _, name := range r.files {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return nil, fmt.Errorf("read path patterns: %w", err)
		}
		for line := range strings.Lines(string(data)) {
			pattern := strings.TrimSuffix(line, "\n")
			if pattern == "" {
				return nil, fmt.Errorf("%s contains an empty pattern", name)
			}
			patterns = append(patterns, pattern)
		}
	}
	if len(patterns) == 0 {
		return nil, fmt.Errorf("no path patterns")
	}
	for _, pattern := range patterns {
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, err
		}
	}
	return regexp.Compile(`(?s)(?:` + strings.Join(patterns, `)|(?:`) + `)`)
}
