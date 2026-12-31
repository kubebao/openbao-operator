#!/usr/bin/env bash
# Read Git's NUL-delimited path list and emit the path outputs for ci_checks.
set -euo pipefail
changed_paths="${1:?expected a path list}"

changed_matches() {
  local result=0
  LC_ALL=C grep -zE "$@" "${changed_paths}" > /dev/null || result=$?
  if (( result > 1 )); then exit "${result}"; fi
  return "${result}"
}

changed_matches_file() {
  changed_matches -f "$1"
}

# Access changes need the manifest and integration tests as well as the
# common E2E lanes (including Security & Tenants) and signed Hardened lane.
access_changed=false
if changed_matches_file 'hack/ci/e2e-access-paths.txt'; then
  access_changed=true
fi

if changed_matches '^(charts/openbao-operator/|config/(crd|policy|rbac)/|hack/helm(chart|values)/|hack/tools/edge_chart/|hack/ci/(test-edge-chart|test-publish-edge-chart|publish-edge-chart|helm-e2e-smoke)\.sh$|hack/dev/tool-versions\.env$)'; then
  echo "chart=true"
else
  echo "chart=false"
fi

if changed_matches_file 'hack/ci/e2e-execution-paths.txt' || changed_matches '^(\.github/((workflows|actions|scripts)/|actionlint\.yaml$)|hack/tools/ci_(checks|report)/|hack/ci/test_e2e_execution\.py$|hack/dev/tool-versions\.env$|hack/ci/)' || changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "workflow=true"
else
  echo "workflow=false"
fi

if changed_matches '^(devenv\.(nix|yaml|lock)$|\.hugo-version$|go\.mod$|hack/dev/(install-ast-grep|verify-devenv)\.sh$|hack/dev/tool-versions\.env$|Makefile|mk/)'; then
  echo "toolchain=true"
else
  echo "toolchain=false"
fi

if changed_matches '^(\.hugo-version$|website/|release-notes/|hack/docs/|CHANGELOG\.md|README\.md|CONTRIBUTING\.md|\.github/actions/docs-build/)'; then
  echo "docs=true"
else
  echo "docs=false"
fi

if changed_matches '^(internal/|cmd/|api/|config/|test/|website/generated/api-reference\.md|go\.(mod|sum)$|vendor/|Makefile|mk/|hack/(ci/|security/osv/|perfcheck/|dev/install-ast-grep\.sh|tools/|helm(chart|values)/|boilerplate\.go\.txt)|\.golangci\.yml|osv-scanner\.toml$)'; then
  echo "go_quality=true"
else
  echo "go_quality=false"
fi

if changed_matches '^\.ast-grep/(sgconfig\.yml$|policy/architecture-boundaries\.yml$|rules/|tests/)'; then
  echo "ast_grep=true"
else
  echo "ast_grep=false"
fi

if changed_matches '^(api/|config/crd/|hack/ci/route-paths\.sh$|hack/tools/(api_inventory|crd_compatibility)/|test/manifests/apicontract/|go\.(mod|sum)$|vendor/|Makefile$|mk/|\.github/(workflows/(ci|release|release-candidate)\.yml|actions/setup-repo-tools/))'; then
  echo "api_contract=true"
else
  echo "api_contract=false"
fi

if changed_matches '^(Dockerfile(\..*)?|go\.mod$|Makefile|mk/|hack/ci/verify-go-toolchain-sync\.sh|\.github/workflows/ci\.yml)'; then
  echo "go_toolchain=true"
else
  echo "go_toolchain=false"
fi

if [[ "${access_changed}" == true ]] ||
  changed_matches '^(internal/|cmd/|api/|config/|go\.(mod|sum)$|vendor/|Makefile|mk/|hack/(perfcheck/|tools/|helm(chart|values)/)|test/(integration/|unit/|perf/|manifests/|e2e/.*_contract_test\.go$)|website/content/docs/configure/argocd-health\.md$)'; then
  echo "go_tests=true"
else
  echo "go_tests=false"
fi

if changed_matches '^(api/|internal/adapter/config/|internal/port/openbao/|internal/service/infra/|internal/app/openbaocluster/|internal/controller/openbaocluster/|go\.(mod|sum)$|vendor/|Makefile$|mk/|hack/ci/openbao-config-compat(\.sh$|/)|hack/tools/openbao/|test/manifests/apicontract/config_compat_workflows_test\.go$|\.github/(workflows/(ci|nightly)\.yml$|actions/(run-openbao-config-compat|setup-repo-tools)/))'; then
  echo "config_compat=true"
else
  echo "config_compat=false"
fi

security_scan=false
dependency_licenses=false
if changed_matches '^(internal/|cmd/|api/|config/|charts/|Dockerfile(\..*)?$|test/e2e/images/|hack/(ci/|tools/|security/osv/)|hack/dev/tool-versions\.env$|go\.(mod|sum)$|vendor/|website/assets/js/|\.github/((workflows|actions|scripts)/|(dependabot|dependency-review-config)\.yml$)|\.(semgrepignore|govulnignore)$|\.trivyignore|\.trivy\.yaml|osv-scanner\.toml$|Makefile|mk/)'; then
  security_scan=true
  dependency_licenses=true
fi
while IFS= read -r -d '' changed_path; do
  case "${changed_path}" in
    # The security job tests the rules against these fixtures. They cannot change a shipped dependency.
    .semgrep/tests/*) security_scan=true ;;
    .semgrep/*)
      security_scan=true
      dependency_licenses=true
      ;;
  esac
done < "${changed_paths}"
echo "security_scan=${security_scan}"
echo "dependency_licenses=${dependency_licenses}"

# The image scans also read their ignore file and the actions that install Trivy and configure Docker.
if changed_matches '^(internal/|cmd/|api/.*\.go$|go\.(mod|sum)$|vendor/|Dockerfile(\..*)?$|\.dockerignore|hack/dev/tool-versions\.env$|Makefile|mk/|\.github/workflows/ci\.yml|\.github/actions/(setup-trivy/|setup-docker-mirror/action\.yml$)|\.trivyignore)'; then
  echo "security_image=true"
else
  echo "security_image=false"
fi

if changed_matches '^(internal/|cmd/|go\.(mod|sum)$|hack/ci/fuzz\.sh|mk/|\.github/workflows/(ci|nightly)\.yml|Makefile)'; then
  echo "fuzz=true"
else
  echo "fuzz=false"
fi

if [[ "${access_changed}" == true ]] ||
  changed_matches '^config/(prometheus|victoriametrics)/.*\.ya?ml$' ||
  changed_matches_file 'hack/ci/e2e-fixture-paths.txt' ||
  changed_matches_file 'hack/ci/e2e-execution-paths.txt' || changed_matches '^(internal/|cmd/|api/|test/e2e/|Dockerfile(\..*)?$|hack/ci/|hack/dev/tool-versions\.env$|go\.(mod|sum)$|vendor/|Makefile|mk/)' || changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "e2e=true"
else
  echo "e2e=false"
fi

if changed_matches '^(api/stability/v1alpha1\.yaml|charts/openbao-operator/|cmd/api-migration/|release-notes/|test/e2e/suites\.yaml|test/fixtures/(api-migration|operator-upgrade)/|Dockerfile(\.init)?$|hack/ci/(operator-upgrade[^/]*|test-operator-upgrade[^/]*|test_e2e_operator_upgrade[^/]*)$|hack/dev/tool-versions\.env$|Makefile|mk/)'; then
  echo "operator_upgrade_e2e=true"
else
  echo "operator_upgrade_e2e=false"
fi

if changed_matches '^(internal/service/backup/|internal/service/restore/|internal/adapter/(storage|storageenv)/|cmd/bao-backup/|test/e2e/(e2e_suite_test\.go|framework/.*|helpers/.*|backup_restore_test\.go|backup_observation\.go|restore_minimal_test\.go|restore_minimal_helpers\.go|suites\.yaml)|hack/tools/e2e_(manifest|plan)/|go\.(mod|sum)$|vendor/|Dockerfile\.backup$|Makefile|mk/)' || changed_matches_file 'hack/ci/e2e-backup-paths.txt' || changed_matches_file 'hack/ci/e2e-lifecycle-paths.txt' || changed_matches_file 'hack/ci/e2e-execution-paths.txt' || changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "e2e_backup=true"
else
  echo "e2e_backup=false"
fi

if changed_matches '^(internal/service/upgrade/|cmd/bao-upgrade/|cmd/controller/check_upgrade\.go$|internal/app/openbaocluster/check_upgrade\.go$|Makefile|mk/)' ||
  changed_matches '^(Dockerfile\.upgrade$|hack/ci/Dockerfile\.fast\.upgrade$|internal/platform/constants/upgrade[^/]*$)' ||
  changed_matches '^(internal/service/identity/|internal/service/workload/(handoff|statefulset_builder[^/]*|voter_publication[^/]*)\.go$|api/v1alpha1/openbaocluster_workload_types\.go$)' ||
  changed_matches '^(config/policy/openbao-restrict-workload-pod-registration(-binding)?\.yaml$|charts/openbao-operator/templates/admission/workload-pod-registration\.yaml$)' ||
  changed_matches '^internal/port/workload/(upgrade_compatibility|revision|strategy|topology|voter_rollout)\.go$' ||
  changed_matches '^test/e2e/(framework/|helpers/)' ||
  changed_matches '^test/e2e/(e2e_suite_test|e2e_versions|operator_helpers|pod_finalizer_test|Upgrade_[^/]*_test|upgrade_fixture|upgrade_probe_observation_test|upgradeversions/versions)\.go$' ||
  changed_matches '^test/e2e/upgrade_(gateway|operation_lock|rolling_execution|snapshot|strategies|version_boundary)_test\.go$' ||
  changed_matches_file 'hack/ci/e2e-lifecycle-paths.txt' ||
  changed_matches_file 'hack/ci/e2e-execution-paths.txt' ||
  changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "e2e_upgrade=true"
else
  echo "e2e_upgrade=false"
fi

# Preserve the extended coverage formerly selected by automatic labels.
extended=false
if changed_matches_file 'hack/ci/e2e-hardened-paths.txt'; then
  extended=true
fi
echo "e2e_hardened_extended=${extended}"
if [[ "${access_changed}" == true || "${extended}" == true ]] ||
  changed_matches '^(test/e2e/GitOps_Contract_test\.go|Makefile|mk/)' || changed_matches_file 'hack/ci/e2e-execution-paths.txt' || changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "e2e_hardened=true"
else
  echo "e2e_hardened=false"
fi

if changed_matches_file 'hack/ci/e2e-seal-paths.txt' || changed_matches_file 'hack/ci/e2e-execution-paths.txt' || changed_matches_file 'hack/ci/e2e-selection-paths.txt'; then
  echo "e2e_seal=true"
else
  echo "e2e_seal=false"
fi
