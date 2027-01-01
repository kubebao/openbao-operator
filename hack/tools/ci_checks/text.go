package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Do not interpolate paths, labels or event data into Make commands. Even shell
// quoting cannot prevent Make from expanding a variable in a label filter.
var safeFilter = regexp.MustCompile(`^[a-zA-Z0-9_:. !&|()-]+$`)

var localChecks = map[string]string{
	"changes": "ci-plan", "lint": "lint-ci", "build-artifacts": "build-linux",
	"operator-upgrade-e2e": "test-e2e-operator-upgrade", "fork-operator-upgrade-e2e": "test-e2e-operator-upgrade",
	"e2e-matrix": "verify-e2e-manifest", "security": "vulncheck semgrep-ci security-scan-fs",
	"security-image": "security-scan-built-images",
	"workflow-lint":  "verify-workflows",
	"test-unit":      "test GO_PACKAGE_PATTERNS=./hack/...", "test-integration": "test-ci", "fuzz": "fuzz",
	"openbao-config-compat": "verify-openbao-config-compat", "docs": "docs-build",
	"helm": "verify-helm helm-test helm-e2e-smoke",
}

// Jobs that run several separate commands, in workflow order.
var localCommands = map[string][]string{
	"repository-checks": {
		"make verify-go-toolchain-sync", "make verify-fmt", "make verify-generated", "make verify-e2e-manifest",
		"go test -count=1 ./hack/tools/api_inventory ./hack/tools/crd_compatibility ./test/manifests/apicontract",
		"make verify-api-contract", "make license-check", "make verify-tidy",
	},
	"openbao-components": {
		"make test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.6.5",
		"make test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"make test-tls-key-exchange-openbao PQ_TLS_TEST_OPENBAO_IMAGE=openbao/openbao:2.7.4",
		"make test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.6.5",
		"make test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:2.7.4",
	},
}

// Keep these instructions static. Workflow steps and repository inputs are
// data, never shell commands to copy into the reproduction instructions.
func localCommand(job string) string {
	if commands := localCommands[job]; commands != nil {
		return strings.Join(commands, "\n    ")
	}
	target := localChecks[job]
	if target == "" {
		if strings.HasPrefix(job, "build-e2e-image") {
			return "hosted only (image build and transport)"
		}
		return "see lane inputs below and the E2E setup guide"
	}
	command := "make " + target
	switch job {
	case "helm":
		return command + "\n    bash hack/ci/verify-openshift-helm.sh"
	case "docs":
		return command + "\n    Also run the documentation fixtures:" +
			"\n    bash hack/docs/test-publish-gh-pages.sh" +
			"\n    bash hack/docs/test-check-published-stable.sh" +
			"\n    python3 hack/docs/test-release-docs.py"
	case matrixJob:
		return command + "\n    For the selected matrix, use the JSON preview with the same inputs." +
			"\n    From a clean checkout: make build-e2e-binaries"
	default:
		return command
	}
}

func (p changePlan) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CI preview only (%s, %s matcher). No tests ran. Duration estimates unknown.\n",
		p.Expected.Event, p.Matcher)
	if p.Mode == localPreview {
		b.WriteString("Local input includes staged, unstaged and untracked paths. HEAD does not identify those edits.\n")
	} else {
		fmt.Fprintf(&b, "Committed input %s (verify against the tested SHA in Actions).\n", p.Expected.SHA)
	}
	fmt.Fprintf(&b, "Diff base %s, head %s, changed paths %d, fork %t\n", p.Base, p.Head, len(p.Paths), p.Fork)
	if p.TestedBase != "" {
		fmt.Fprintf(&b, "First parent of the tested merge %s\n", p.TestedBase)
	}
	b.WriteString("\nSelected checks, reasons and local commands (use an isolated test environment)\n")
	b.WriteString("Local commands omit hosted setup, artifact transfers and credential handling.\n")
	var omitted []string
	for _, job := range slices.Sorted(maps.Keys(p.Expected.Checks)) {
		if !p.Expected.Checks[job] {
			omitted = append(omitted, job)
			continue
		}
		fmt.Fprintf(&b, "  %s [%s]  %s\n", job, strings.Join(p.Reasons[job], ", "), localCommand(job))
	}
	for _, lane := range p.Lanes {
		cases, _ := lane["expected_case_ids"].([]any)
		fmt.Fprintf(&b, "  Lane %q, scope %q, %d cases\n", lane["id"], lane["pr_scope"], len(cases))
		if filter := lane.text("label_filter"); strings.TrimSpace(filter) != "" && safeFilter.MatchString(filter) {
			fmt.Fprintf(&b, "    After lane setup: make test-e2e-ci E2E_LABEL_FILTER='%s'\n", filter)
		}
	}
	if len(p.Lanes) > 0 {
		b.WriteString("Use the JSON matrix for exact versions, label filters and case IDs.\n")
	}
	b.WriteString("\nOmitted by event, path, request or image transport policy\n  " + strings.Join(omitted, ", ") + "\n")
	if p.Expected.Reason != "" {
		b.WriteString(p.Expected.Reason + "\n")
	}
	if len(p.Unrouted) > 0 {
		fmt.Fprintf(&b, "Paths without a matching rule: %d (see JSON)\n", len(p.Unrouted))
	}
	b.WriteString("Separate workflows such as CodeQL are outside this plan.\n")
	return b.String()
}
