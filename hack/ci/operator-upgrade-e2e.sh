#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
FIXTURE_DIR="${ROOT_DIR}/test/fixtures/operator-upgrade"
MIGRATION_FIXTURE_DIR="${ROOT_DIR}/test/fixtures/api-migration"
# The API stability inventory retains its original contract baseline. Runtime
# upgrade qualification follows the previous stable operator release instead.
# shellcheck source=../../test/fixtures/operator-upgrade/versions.env
source "${FIXTURE_DIR}/versions.env"
# shellcheck source=../../test/fixtures/operator-upgrade/legacy-bootstrap.env
source "${FIXTURE_DIR}/legacy-bootstrap.env"

FROM_VERSION="${OPERATOR_UPGRADE_E2E_FROM_VERSION:-${OPERATOR_UPGRADE_BASELINE}}"
BASELINE_CHART="${OPERATOR_UPGRADE_E2E_BASELINE_CHART:-${OPERATOR_UPGRADE_BASELINE_CHART}}"
BASELINE_CHART_PIN="${BASELINE_CHART}@${OPERATOR_UPGRADE_BASELINE_CHART_DIGEST}"
MIGRATION_FROM_VERSION="${OPERATOR_UPGRADE_MIGRATION_BASELINE}"
MIGRATION_TO_VERSION="${OPERATOR_UPGRADE_MIGRATION_TARGET}"
TARGET_RELEASE="${OPERATOR_UPGRADE_E2E_TARGET_RELEASE:-${OPERATOR_UPGRADE_TARGET_RELEASE:-$(jq -er '."."' "${ROOT_DIR}/.release-please-manifest.json")}}"
TARGET_VERSION="${OPERATOR_UPGRADE_E2E_TARGET_VERSION:-${TARGET_RELEASE}-e2e}"
VERIFY_ONLY="${OPERATOR_UPGRADE_E2E_VERIFY_ONLY:-false}"
LEGACY_SEED_VERSION="${OPERATOR_UPGRADE_LEGACY_SEED}"
LEGACY_SEED_INIT_IMAGE="${OPERATOR_UPGRADE_LEGACY_SEED_INIT_IMAGE}"
BASELINE_MANAGER_IMAGE="${OPERATOR_UPGRADE_E2E_BASELINE_MANAGER_IMAGE:-${OPERATOR_UPGRADE_BASELINE_MANAGER_IMAGE}}"
# Legacy fixtures cross the API boundary under published artifacts first. The
# candidate handoff always tests an in-place upgrade within kubebao.org.
BOOTSTRAP_SOURCE_VERSION="${OPERATOR_UPGRADE_BOOTSTRAP_SOURCE}"
BOOTSTRAP_CHART_PIN="${OPERATOR_UPGRADE_BOOTSTRAP_CHART}"
BOOTSTRAP_MANAGER_IMAGE="${OPERATOR_UPGRADE_BOOTSTRAP_MANAGER_IMAGE}"
BOOTSTRAP_INIT_IMAGE="${OPERATOR_UPGRADE_BOOTSTRAP_INIT_IMAGE}"
TARGET_GROUP="kubebao.org"

KIND_BIN="${KIND:-kind}"
KUBECTL_BIN="${KUBECTL:-kubectl}"
HELM_BIN="${HELM:-helm}"
HELM_INSTALL_BIN="${HELM_INSTALL:-${HELM_BIN}}"
DOCKER_BIN="${DOCKER:-docker}"
CLUSTER_NAME="${OPERATOR_UPGRADE_E2E_KIND_CLUSTER:-openbao-operator-upgrade-e2e}"
KUBERNETES_VERSION="${OPERATOR_UPGRADE_E2E_KUBERNETES_VERSION:-}"
if [[ -z "${KUBERNETES_VERSION}" ]]; then
  KUBERNETES_VERSION="$(
    sed -nE 's/^[[:space:]]*primary:[[:space:]]*"?([^"[:space:]]+)"?.*$/\1/p' \
      "${ROOT_DIR}/test/e2e/suites.yaml" | head -n1
  )"
fi
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-kindest/node:v${KUBERNETES_VERSION}}"
KEEP_CLUSTER="${OPERATOR_UPGRADE_E2E_KEEP_CLUSTER:-false}"
REGISTRY_NAME="${OPERATOR_UPGRADE_E2E_REGISTRY_NAME:-${CLUSTER_NAME}-registry}"
REGISTRY_IMAGE="${OPERATOR_UPGRADE_E2E_REGISTRY_IMAGE:-registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373}"

MANAGER_SOURCE="${OPERATOR_UPGRADE_E2E_MANAGER_SOURCE:-}"
INIT_SOURCE="${OPERATOR_UPGRADE_E2E_INIT_SOURCE:-}"
LOCAL_MANAGER_IMAGE="operator-upgrade.local/openbao-operator:${TARGET_VERSION}"
LOCAL_INIT_IMAGE="operator-upgrade.local/openbao-init:${TARGET_VERSION}"

OPERATOR_NAMESPACE="openbao-operator-system"
TENANT_NAMESPACE="openbao-upgrade-e2e"
CLUSTER_RESOURCE="openbaocluster/operator-upgrade"
PVC_RESOURCE="persistentvolumeclaim/data-operator-upgrade-0"
TRANSIT_CLUSTER_RESOURCE="openbaocluster/operator-upgrade-transit"
HARDENED_CLUSTER_RESOURCE="openbaocluster/operator-upgrade-hardened"
# Resolve the source release at the coordinates pinned in its fixture.
DEFAULT_HARDENED_INIT_IMAGE="${OPERATOR_UPGRADE_BASELINE_INIT_IMAGE}"
HARDENED_INIT_IMAGE_REPOSITORY="${DEFAULT_HARDENED_INIT_IMAGE%@*}"
HARDENED_INIT_IMAGE="${OPERATOR_UPGRADE_E2E_HARDENED_INIT_IMAGE:-${DEFAULT_HARDENED_INIT_IMAGE}}"

require_command() {
  local command_name="$1"
  if ! command -v "${command_name}" >/dev/null 2>&1; then
    echo "${command_name} is required" >&2
    exit 1
  fi
}

verify_hardened_init_image() {
  local baseline_ref="${HARDENED_INIT_IMAGE_REPOSITORY}:${FROM_VERSION}"
  local baseline_digest=""
  local expected_image=""

  if ! baseline_digest="$(
    "${DOCKER_BIN}" buildx imagetools inspect "${baseline_ref}" \
      --format '{{json .Manifest.Digest}}' | tr -d '"'
  )"; then
    echo "failed to resolve baseline Hardened upgrade helper: ${baseline_ref}" >&2
    return 1
  fi
  if ! [[ "${baseline_digest}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "baseline Hardened upgrade helper returned an invalid digest: ${baseline_digest}" >&2
    return 1
  fi

  expected_image="${HARDENED_INIT_IMAGE_REPOSITORY}@${baseline_digest}"
  if [[ "${DEFAULT_HARDENED_INIT_IMAGE}" != "${expected_image}" ]]; then
    echo "default Hardened upgrade helper does not match ${baseline_ref}" >&2
    echo "expected ${expected_image}, got ${DEFAULT_HARDENED_INIT_IMAGE}" >&2
    return 1
  fi

  echo "Verified baseline Hardened upgrade helper: ${DEFAULT_HARDENED_INIT_IMAGE}"
  if [[ -n "${OPERATOR_UPGRADE_E2E_HARDENED_INIT_IMAGE:-}" ]]; then
    "${DOCKER_BIN}" buildx imagetools inspect "${HARDENED_INIT_IMAGE}" >/dev/null
    echo "Verified overridden Hardened upgrade helper: ${HARDENED_INIT_IMAGE}"
  fi
}

verify_baseline_manager_image() {
  local repository="${BASELINE_MANAGER_IMAGE%@*}"
  local digest
  digest="$("${DOCKER_BIN}" buildx imagetools inspect "${repository}:${FROM_VERSION}" \
    --format '{{json .Manifest.Digest}}' | tr -d '"')"
  assert_equal "Baseline manager tag does not match the reviewed image pin" \
    "${BASELINE_MANAGER_IMAGE}" "${repository}@${digest}"
}

assert_equal() {
  local description="$1"
  local expected="$2"
  local actual="$3"

  if [[ "${actual}" != "${expected}" ]]; then
    echo "${description}: expected ${expected}, got ${actual}" >&2
    return 1
  fi
}

wait_for_statefulset_init_image() {
  local statefulset_name="$1"
  local expected_image="$2"
  local deadline=$((SECONDS + 600))
  local actual_image=""

  while ((SECONDS < deadline)); do
    actual_image="$(
      "${KUBECTL_BIN}" get "statefulset/${statefulset_name}" -n "${TENANT_NAMESPACE}" -o json 2>/dev/null | \
        jq -r '.spec.template.spec.initContainers[]? | select(.name == "bao-config-init") | .image' || true
    )"
    if [[ "${actual_image}" == "${expected_image}" ]]; then
      return 0
    fi
    sleep 5
  done

  echo "StatefulSet ${statefulset_name} init image did not converge to ${expected_image}; got ${actual_image}" >&2
  return 1
}

wait_for_baseline_pods() {
  local cluster_name="$1"
  local replicas="$2"
  local deadline=$((SECONDS + 600))
  while ((SECONDS < deadline)); do
    if "${KUBECTL_BIN}" get pods -n "${TENANT_NAMESPACE}" \
      -l "openbao.org/cluster=${cluster_name}" -o json | \
      jq -e --arg image "${DEFAULT_HARDENED_INIT_IMAGE}" --argjson replicas "${replicas}" '
        [.items[] | select(.metadata.deletionTimestamp == null)] |
        length == $replicas and all(.[];
          any(.spec.initContainers[]?; .name == "bao-config-init" and .image == $image) and
          any(.status.conditions[]?; .type == "Ready" and .status == "True"))' >/dev/null; then
      return 0
    fi
    sleep 5
  done
  echo "Baseline ${FROM_VERSION} helper Pods did not become ready for ${cluster_name}" >&2
  return 1
}

verify_baseline_data() {
  local fixture="$1"
  local job_name="$2"
  "${KUBECTL_BIN}" create --dry-run=client -f "${FIXTURE_DIR}/${fixture}" -o json | \
    jq --arg name "${job_name}" '.metadata.name = $name' | \
    "${KUBECTL_BIN}" apply -f - >/dev/null
  "${KUBECTL_BIN}" wait "job/${job_name}" -n "${TENANT_NAMESPACE}" \
    --for=condition=Complete --timeout=5m >/dev/null
  assert_equal "Pre-upgrade data changed under the published baseline" "preserved" \
    "$("${KUBECTL_BIN}" logs -n "${TENANT_NAMESPACE}" "job/${job_name}" | tr -d '\r\n')"
}

pvc_uid_set() {
  local cluster_name="$1"
  local replica_count="$2"
  local index
  local uid
  local uid_lines=""

  for ((index = 0; index < replica_count; index++)); do
    uid="$(
      "${KUBECTL_BIN}" get "persistentvolumeclaim/data-${cluster_name}-${index}" \
        -n "${TENANT_NAMESPACE}" \
        -o jsonpath='{.metadata.uid}'
    )"
    uid_lines+="${uid}"$'\n'
  done

  jq -Rsc 'split("\n") | map(select(length > 0)) | sort' <<<"${uid_lines}"
}

# Published-baseline identities must survive the candidate's in-place upgrade.
assert_cluster_continues() {
  local resource="$1"
  local source_uid="$2"
  assert_equal "${resource} UID changed during the operator upgrade" "${source_uid}" \
    "$("${KUBECTL_BIN}" get "${resource}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
}

assert_statefulset_continues() {
  local name="$1"
  local source_uid="$2"
  assert_equal "StatefulSet ${name} UID changed during the operator upgrade" "${source_uid}" \
    "$("${KUBECTL_BIN}" get "statefulset/${name}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
}

assert_resource_absent() {
  local resource="$1"

  if "${KUBECTL_BIN}" get "${resource}" -n "${TENANT_NAMESPACE}" >/dev/null 2>&1; then
    echo "Unexpected resource exists: ${TENANT_NAMESPACE}/${resource}" >&2
    return 1
  fi
}

render_hardened_fixture() {
  awk \
    -v default_image="${DEFAULT_HARDENED_INIT_IMAGE}" \
    -v selected_image="${HARDENED_INIT_IMAGE}" \
    -v candidate_pr="${E2E_CANDIDATE_PR:-}" '
      $0 == "spec:" && candidate_pr != "" {
        print
        print "  operatorImageVerification:"
        print "    enabled: true"
        print "    failurePolicy: Block"
        print "    issuer: https://token.actions.githubusercontent.com"
        print "    subject: https://github.com/kubebao/openbao-operator/.github/workflows/reusable-build.yml@refs/pull/" candidate_pr "/merge"
        next
      }
      $0 == "    image: \"" default_image "\"" {
        $0 = "    image: \"" selected_image "\""
      }
      { print }
    ' "${FIXTURE_DIR}/hardened-cluster.yaml"
}

apply_published_hardened_fixture() {
  local manifest="${WORK_DIR}/published-hardened.yaml"
  # Migration preserves per-Cluster helper pins. Replace the old explicit pin
  # with the published baseline helper before checking baseline reconciliation.
  HARDENED_INIT_IMAGE="${DEFAULT_HARDENED_INIT_IMAGE}" E2E_CANDIDATE_PR="" \
    render_hardened_fixture >"${manifest}"
  "${API_MIGRATION_BIN}" convert --write "${manifest}" >/dev/null
  inject_api_server_endpoint_ips "${api_server_endpoint_ips}" <"${manifest}" | \
    "${KUBECTL_BIN}" apply -f - >/dev/null
}

discover_api_server_endpoint_ips() {
  "${KUBECTL_BIN}" get endpointslices.discovery.k8s.io \
    -n default \
    -l kubernetes.io/service-name=kubernetes \
    -o json | \
    jq -ce '[
      .items[].endpoints[]? |
      select(.conditions.ready != false) |
      .addresses[]?
    ] | unique | select(length > 0)'
}

inject_api_server_endpoint_ips() {
  local endpoint_ips="$1"

  "${KUBECTL_BIN}" create --dry-run=client -f - -o json | \
    jq --argjson endpoint_ips "${endpoint_ips}" \
      '.spec.network.apiServerEndpointIPs = $endpoint_ips'
}

# wait_for_workloads_settled waits until every fixture StatefulSet has finished
# its rollout and stayed unchanged for 30 seconds: an operator upgrade rolls
# them shortly after its Deployments become ready.
wait_for_workloads_settled() {
  local deadline=$((SECONDS + 900))
  local previous=""
  local current=""
  local stable=0
  local request_timeout
  local poll_interval

  while ((SECONDS < deadline)); do
    request_timeout=$((deadline - SECONDS))
    if ((request_timeout <= 0)); then
      break
    fi
    if ((request_timeout > 30)); then
      request_timeout=30
    fi
    if ! current="$(
      "${KUBECTL_BIN}" get statefulsets -n "${TENANT_NAMESPACE}" -o json \
        --request-timeout="${request_timeout}s" | jq -c '
        [.items[] | {name: .metadata.name, generation: .metadata.generation,
          settled: ((.status.observedGeneration // 0) == .metadata.generation and
            (.status.currentRevision // "") != "" and .status.currentRevision == .status.updateRevision and
            (.status.readyReplicas // 0) == .spec.replicas and (.status.updatedReplicas // 0) == .spec.replicas)}]'
    )"; then
      echo "Failed to sample fixture StatefulSets; retrying within the settlement deadline" >&2
      current=""
    fi
    if ((SECONDS >= deadline)); then
      break
    fi
    if [[ -n "${current}" ]] && jq -e '
      any(.[]; .name == "operator-upgrade-hardened") and all(.[]; .settled)
    ' <<<"${current}" >/dev/null && [[ "${current}" == "${previous}" ]]; then
      stable=$((stable + 1))
      if ((stable >= 6)); then
        return 0
      fi
    else
      stable=0
    fi
    previous="${current}"
    poll_interval=$((deadline - SECONDS))
    if ((poll_interval > 5)); then
      poll_interval=5
    fi
    if ((poll_interval > 0)); then
      sleep "${poll_interval}"
    fi
  done
  echo "fixture StatefulSets did not settle: ${current}" >&2
  return 1
}

wait_for_hardened_cluster() {
  "${KUBECTL_BIN}" wait "${HARDENED_CLUSTER_RESOURCE}" \
    -n "${TENANT_NAMESPACE}" \
    --for=condition=Available \
    --timeout=12m >/dev/null
  "${KUBECTL_BIN}" wait "${HARDENED_CLUSTER_RESOURCE}" \
    -n "${TENANT_NAMESPACE}" \
    --for=jsonpath='{.status.selfInitialized}'=true \
    --timeout=12m >/dev/null
  "${KUBECTL_BIN}" wait "${HARDENED_CLUSTER_RESOURCE}" \
    -n "${TENANT_NAMESPACE}" \
    --for=condition=ProductionReady \
    --timeout=12m >/dev/null
  "${KUBECTL_BIN}" rollout status statefulset/operator-upgrade-hardened \
    -n "${TENANT_NAMESPACE}" \
    --timeout=12m >/dev/null
  # A partitioned rollout can report success while old voters remain. Wait for
  # every replacement before selecting an active Pod for JWT migration.
  echo "Waiting for all fixture voter replacements to finish..." >&2
  wait_for_workloads_settled
}

create_transit_credentials_secret() {
  local token
  local ca_cert

  token="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-transit-root-token \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data.token'
  )"
  ca_cert="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-transit-tls-ca \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data["ca.crt"]'
  )"

  jq -n \
    --arg namespace "${TENANT_NAMESPACE}" \
    --arg token "${token}" \
    --arg ca_cert "${ca_cert}" \
    '{
      apiVersion: "v1",
      kind: "Secret",
      metadata: {
        name: "operator-upgrade-transit-credentials",
        namespace: $namespace
      },
      type: "Opaque",
      data: {
        token: $token,
        "ca.crt": $ca_cert
      }
    }' | "${KUBECTL_BIN}" apply -f - >/dev/null
}

create_external_tls_secrets() {
  local ca_cert
  local ca_key
  local server_cert
  local server_key

  ca_cert="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-hardened-ca-material \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data["tls.crt"]'
  )"
  ca_key="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-hardened-ca-material \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data["tls.key"]'
  )"
  server_cert="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-hardened-server-material \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data["tls.crt"]'
  )"
  server_key="$(
    "${KUBECTL_BIN}" get secret/operator-upgrade-hardened-server-material \
      -n "${TENANT_NAMESPACE}" \
      -o json | jq -er '.data["tls.key"]'
  )"

  jq -n \
    --arg namespace "${TENANT_NAMESPACE}" \
    --arg ca_cert "${ca_cert}" \
    --arg ca_key "${ca_key}" \
    '{
      apiVersion: "v1",
      kind: "Secret",
      metadata: {
        name: "operator-upgrade-hardened-tls-ca",
        namespace: $namespace
      },
      type: "Opaque",
      data: {
        "ca.crt": $ca_cert,
        "ca.key": $ca_key
      }
    }' | "${KUBECTL_BIN}" apply -f - >/dev/null

  jq -n \
    --arg namespace "${TENANT_NAMESPACE}" \
    --arg ca_cert "${ca_cert}" \
    --arg server_cert "${server_cert}" \
    --arg server_key "${server_key}" \
    '{
      apiVersion: "v1",
      kind: "Secret",
      metadata: {
        name: "operator-upgrade-hardened-tls-server",
        namespace: $namespace
      },
      type: "kubernetes.io/tls",
      data: {
        "ca.crt": $ca_cert,
        "tls.crt": $server_cert,
        "tls.key": $server_key
      }
    }' | "${KUBECTL_BIN}" apply -f - >/dev/null
}

verify_harness() {
  if [[ -n "${E2E_CANDIDATE_PR:-}" && ! "${E2E_CANDIDATE_PR}" =~ ^[1-9][0-9]*$ ]]; then
    echo "candidate helper trust requires a positive PR number" >&2
    exit 1
  fi
  local required_files=(
    "${FIXTURE_DIR}/versions.env"
    "${FIXTURE_DIR}/legacy-bootstrap.env"
    "${ROOT_DIR}/hack/ci/operator-upgrade-baseline.py"
    "${ROOT_DIR}/hack/ci/operator-upgrade-jwt-migration.py"
    "${ROOT_DIR}/release-notes/${MIGRATION_TO_VERSION}.md"
    "${MIGRATION_FIXTURE_DIR}/${MIGRATION_FROM_VERSION}-openbaocluster.yaml"
    "${MIGRATION_FIXTURE_DIR}/${MIGRATION_TO_VERSION}-openbaocluster.yaml"
    "${FIXTURE_DIR}/tenant.yaml"
    "${FIXTURE_DIR}/cluster.yaml"
    "${FIXTURE_DIR}/seed-data-job.yaml"
    "${FIXTURE_DIR}/read-data-job.yaml"
    "${FIXTURE_DIR}/transit-cluster.yaml"
    "${FIXTURE_DIR}/transit-config-job.yaml"
    "${FIXTURE_DIR}/hardened-tls.yaml"
    "${FIXTURE_DIR}/hardened-cluster.yaml"
    "${FIXTURE_DIR}/hardened-seed-data-job.yaml"
    "${FIXTURE_DIR}/hardened-read-data-job.yaml"
    "${FIXTURE_DIR}/post-upgrade-tenant.yaml"
    "${FIXTURE_DIR}/static-restore-token-guardrail.yaml"
  )

  if [[ -z "${FROM_VERSION}" || -z "${TARGET_RELEASE}" || -z "${MIGRATION_TO_VERSION}" ]]; then
    echo "operator upgrade baseline and target release must be set" >&2
    exit 1
  fi
  if ! [[ "${FROM_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "operator upgrade baseline must be a stable semver: ${FROM_VERSION}" >&2
    exit 1
  fi
  if ! [[ "${LEGACY_SEED_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "legacy seed operator must be a stable semver" >&2
    exit 1
  fi
  if ! [[ "${BASELINE_MANAGER_IMAGE}" =~ ^ghcr\.io/(dc-tec|kubebao)/openbao-operator@sha256:[0-9a-f]{64}$ ]]; then
    echo "baseline manager must be an immutable official image" >&2
    exit 1
  fi
  if ! [[ "${OPERATOR_UPGRADE_BASELINE_CHART_DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "baseline chart must have a reviewed immutable digest" >&2
    exit 1
  fi
  if ! [[ "${LEGACY_SEED_INIT_IMAGE}" =~ ^ghcr\.io/(dc-tec|kubebao)/openbao-init@sha256:[0-9a-f]{64}$ ]]; then
    echo "legacy seed helper must be an immutable official image" >&2
    exit 1
  fi
  if ! [[ "${BOOTSTRAP_SOURCE_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ &&
          "${BOOTSTRAP_CHART_PIN}" =~ ^oci://ghcr\.io/kubebao/charts/openbao-operator@sha256:[0-9a-f]{64}$ &&
          "${BOOTSTRAP_MANAGER_IMAGE}" =~ ^ghcr\.io/kubebao/openbao-operator@sha256:[0-9a-f]{64}$ &&
          "${BOOTSTRAP_INIT_IMAGE}" =~ ^ghcr\.io/kubebao/openbao-init@sha256:[0-9a-f]{64}$ ]]; then
    echo "legacy bootstrap must use reviewed published source artifacts" >&2
    exit 1
  fi
  if ! [[ "${TARGET_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.-]+)?$ ]]; then
    echo "operator upgrade target must be a semver-compatible image tag: ${TARGET_VERSION}" >&2
    exit 1
  fi
  if ! [[ "${HARDENED_INIT_IMAGE}" =~ ^ghcr\.io/(dc-tec|kubebao)/openbao-init@sha256:[0-9a-f]{64}$ ]]; then
    echo "hardened upgrade helper must be an immutable official openbao-init digest: ${HARDENED_INIT_IMAGE}" >&2
    exit 1
  fi
  for path in "${required_files[@]}"; do
    if [[ ! -f "${path}" ]]; then
      echo "operator upgrade E2E input is missing: ${path}" >&2
      exit 1
    fi
  done
  if ! grep -Fq "### Upgrade from ${MIGRATION_FROM_VERSION}" "${ROOT_DIR}/release-notes/${MIGRATION_TO_VERSION}.md"; then
    echo "release notes must document the ${MIGRATION_FROM_VERSION} API migration path" >&2
    exit 1
  fi
  if ! grep -Fq "image: \"${DEFAULT_HARDENED_INIT_IMAGE}\"" "${FIXTURE_DIR}/hardened-cluster.yaml"; then
    echo "hardened upgrade fixture must use the pinned default helper ${DEFAULT_HARDENED_INIT_IMAGE}" >&2
    exit 1
  fi

  if ! [[ "${BASELINE_CHART}" =~ ^oci://ghcr\.io/(dc-tec|kubebao)/charts/openbao-operator$ ]]; then
    echo "operator upgrade baseline chart must use the official OCI chart coordinates: ${BASELINE_CHART}" >&2
    exit 1
  fi

  echo "Operator upgrade E2E harness verified: ${FROM_VERSION} -> ${TARGET_VERSION} (baseline chart: ${BASELINE_CHART}; API migration fixtures: ${MIGRATION_FROM_VERSION} -> ${MIGRATION_TO_VERSION}; in-place upgrade; legacy bootstrap from ${BOOTSTRAP_SOURCE_VERSION})"
}

verify_harness
if [[ "${VERIFY_ONLY}" == "true" ]]; then
  exit 0
fi

for command_name in "${KIND_BIN}" "${KUBECTL_BIN}" "${HELM_INSTALL_BIN}" "${HELM_BIN}" "${DOCKER_BIN}" jq python3; do
  require_command "${command_name}"
done
verify_hardened_init_image
verify_baseline_manager_image

WORK_DIR="$(mktemp -d)"
KUBECONFIG_PATH="${WORK_DIR}/kubeconfig"
CANDIDATE_CHART="${WORK_DIR}/openbao-operator"
API_MIGRATION_BIN_DIR="${WORK_DIR}/api-migration-bin"
API_MIGRATION_BIN="${API_MIGRATION_BIN_DIR}/api-migration"
CLUSTER_CREATED=false
REGISTRY_CREATED=false

collect_diagnostics() {
  echo "Collecting operator upgrade diagnostics..." >&2
  "${KUBECTL_BIN}" get pods -A -o wide >&2 || true
  for group in openbao.org kubebao.org; do
    "${KUBECTL_BIN}" get "openbaotenants.${group},openbaoclusters.${group},openbaorestores.${group}" -A -o yaml >&2 || true
  done
  "${KUBECTL_BIN}" get certificates,issuers -A -o wide >&2 || true
  "${KUBECTL_BIN}" get jobs -A -o wide >&2 || true
  "${KUBECTL_BIN}" get events -A --sort-by=.lastTimestamp >&2 || true
  for job_name in \
    operator-upgrade-seed \
    operator-upgrade-read \
    operator-upgrade-baseline-read \
    operator-upgrade-bootstrap-read \
    operator-upgrade-hardened-bootstrap-read \
    operator-upgrade-transit-config \
    operator-upgrade-hardened-seed \
    operator-upgrade-hardened-read \
    operator-upgrade-hardened-baseline-read; do
    "${KUBECTL_BIN}" logs -n "${TENANT_NAMESPACE}" "job/${job_name}" >&2 || true
  done
  "${KUBECTL_BIN}" logs -n "${OPERATOR_NAMESPACE}" -l app.kubernetes.io/name=openbao-operator \
    --all-containers --prefix --tail=200 >&2 || true
}

cleanup() {
  local status="$?"
  if [[ "${status}" -ne 0 && "${CLUSTER_CREATED}" == "true" ]]; then
    collect_diagnostics
  fi
  if [[ "${CLUSTER_CREATED}" == "true" ]]; then
    if [[ "${KEEP_CLUSTER}" == "true" ]]; then
      echo "Keeping Kind cluster ${CLUSTER_NAME}; kubeconfig was ${KUBECONFIG_PATH}" >&2
    else
      "${KIND_BIN}" delete cluster --name "${CLUSTER_NAME}" >/dev/null 2>&1 || true
    fi
  fi
  if [[ "${REGISTRY_CREATED}" == "true" ]]; then
    if [[ "${KEEP_CLUSTER}" == "true" ]]; then
      echo "Keeping candidate image registry ${REGISTRY_NAME}" >&2
    else
      "${DOCKER_BIN}" rm --force "${REGISTRY_NAME}" >/dev/null 2>&1 || true
    fi
  fi
  if [[ "${KEEP_CLUSTER}" != "true" ]]; then
    rm -rf -- "${WORK_DIR}"
  fi
  return "${status}"
}
trap cleanup EXIT

# Helm 4 writes OCI pull messages to stdout. Read CRDs from the downloaded
# archive so those messages cannot enter the manifest stream sent to kubectl.
baseline_chart_dir="${WORK_DIR}/baseline-chart"
mkdir "${baseline_chart_dir}"
"${HELM_BIN}" pull "${BASELINE_CHART_PIN}" --destination "${baseline_chart_dir}" >&2
baseline_chart_archives=("${baseline_chart_dir}"/*.tgz)
if [[ "${#baseline_chart_archives[@]}" -ne 1 || ! -f "${baseline_chart_archives[0]}" ]]; then
  echo "expected exactly one baseline chart archive from the digest pull" >&2
  exit 1
fi
baseline_chart_archive="${baseline_chart_archives[0]}"
# The published migration CLI requires a chart directory, not an archive.
tar -xzf "${baseline_chart_archive}" -C "${baseline_chart_dir}"
baseline_chart="${baseline_chart_dir}/openbao-operator"
bootstrap_chart_dir="${WORK_DIR}/bootstrap-chart"
mkdir "${bootstrap_chart_dir}"
"${HELM_BIN}" pull "${BOOTSTRAP_CHART_PIN}" --destination "${bootstrap_chart_dir}" >&2
bootstrap_chart_archives=("${bootstrap_chart_dir}"/*.tgz)
if [[ "${#bootstrap_chart_archives[@]}" -ne 1 || ! -f "${bootstrap_chart_archives[0]}" ]]; then
  echo "expected exactly one published bootstrap chart" >&2
  exit 1
fi
bootstrap_chart_archive="${bootstrap_chart_archives[0]}"


if "${KIND_BIN}" get clusters | grep -qx "${CLUSTER_NAME}"; then
  echo "Kind cluster ${CLUSTER_NAME} already exists; choose another OPERATOR_UPGRADE_E2E_KIND_CLUSTER" >&2
  exit 1
fi
if "${DOCKER_BIN}" container inspect "${REGISTRY_NAME}" >/dev/null 2>&1; then
  echo "Docker container ${REGISTRY_NAME} already exists; choose another OPERATOR_UPGRADE_E2E_REGISTRY_NAME" >&2
  exit 1
fi

echo "Creating Kind ${KUBERNETES_VERSION} cluster ${CLUSTER_NAME}..." >&2
"${KIND_BIN}" create cluster \
  --name "${CLUSTER_NAME}" \
  --image "${KIND_NODE_IMAGE}" \
  --kubeconfig "${KUBECONFIG_PATH}"
CLUSTER_CREATED=true
export KUBECONFIG="${KUBECONFIG_PATH}"

echo "Starting candidate image registry ${REGISTRY_NAME}..." >&2
"${DOCKER_BIN}" run \
  --detach \
  --name "${REGISTRY_NAME}" \
  --publish 127.0.0.1::5000 \
  "${REGISTRY_IMAGE}" >/dev/null
REGISTRY_CREATED=true
"${DOCKER_BIN}" network connect kind "${REGISTRY_NAME}"
registry_endpoint="$("${DOCKER_BIN}" port "${REGISTRY_NAME}" 5000/tcp | head -n1)"
registry_port="${registry_endpoint##*:}"
if ! [[ "${registry_port}" =~ ^[0-9]+$ ]]; then
  echo "failed to resolve the candidate registry port: ${registry_endpoint}" >&2
  exit 1
fi

while IFS= read -r node_name; do
  if [[ -z "${node_name}" ]]; then
    continue
  fi
  "${DOCKER_BIN}" exec "${node_name}" mkdir -p /etc/containerd/certs.d/operator-upgrade.local
  "${DOCKER_BIN}" exec --interactive "${node_name}" \
    tee /etc/containerd/certs.d/operator-upgrade.local/hosts.toml >/dev/null <<EOF
server = "https://operator-upgrade.local"

[host."http://${REGISTRY_NAME}:5000"]
  capabilities = ["pull", "resolve"]
EOF
done < <("${KIND_BIN}" get nodes --name "${CLUSTER_NAME}")

api_server_endpoint_ips="$(discover_api_server_endpoint_ips)"
echo "Kubernetes API server endpoint IPs: ${api_server_endpoint_ips}" >&2

prepare_candidate_image() {
  local source_image="$1"
  local local_image="$2"
  local build_target="$3"
  local registry_image="127.0.0.1:${registry_port}/${local_image#*/}"

  if [[ "${OPERATOR_UPGRADE_E2E_IMAGE_TRANSPORT:-registry}" == "artifact" && -z "${source_image}" ]]; then
    echo "Artifact transport requires a recorded candidate image" >&2
    return 1
  fi
  if [[ -n "${source_image}" ]]; then
    case "${OPERATOR_UPGRADE_E2E_IMAGE_TRANSPORT:-registry}" in
      registry) "${DOCKER_BIN}" pull "${source_image}" ;;
      artifact) "${DOCKER_BIN}" image inspect "${source_image}" >/dev/null ;;
      *) echo "Unknown candidate image transport" >&2; return 1 ;;
    esac
    "${DOCKER_BIN}" tag "${source_image}" "${local_image}"
  else
    make "${build_target}" IMG="${local_image}"
  fi
  "${DOCKER_BIN}" tag "${local_image}" "${registry_image}"
  "${DOCKER_BIN}" push "${registry_image}"
}

cd "${ROOT_DIR}"
prepare_candidate_image "${MANAGER_SOURCE}" "${LOCAL_MANAGER_IMAGE}" docker-build
prepare_candidate_image "${INIT_SOURCE}" "${LOCAL_INIT_IMAGE}" docker-build-init

echo "Installing cert-manager..." >&2
"${KUBECTL_BIN}" apply -f \
  https://github.com/cert-manager/cert-manager/releases/download/v1.19.1/cert-manager.yaml >/dev/null
"${KUBECTL_BIN}" wait deployment \
  -n cert-manager \
  -l app.kubernetes.io/instance=cert-manager \
  --for=condition=Available \
  --timeout=5m >/dev/null

echo "Installing legacy fixture seed operator ${LEGACY_SEED_VERSION}..." >&2
echo "Install client: $("${HELM_INSTALL_BIN}" version --short)" >&2
"${HELM_INSTALL_BIN}" install openbao-operator "${BASELINE_CHART}" \
  --version "${LEGACY_SEED_VERSION}" \
  --namespace "${OPERATOR_NAMESPACE}" \
  --create-namespace \
  --wait \
  --timeout 5m >/dev/null

"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/tenant.yaml" >/dev/null
"${KUBECTL_BIN}" wait "openbaotenant/openbao-upgrade-e2e" \
  -n "${OPERATOR_NAMESPACE}" \
  --for=jsonpath='{.status.provisioned}'=true \
  --timeout=5m >/dev/null

inject_api_server_endpoint_ips "${api_server_endpoint_ips}" < "${FIXTURE_DIR}/cluster.yaml" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
"${KUBECTL_BIN}" wait "${CLUSTER_RESOURCE}" \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Available \
  --timeout=10m >/dev/null
"${KUBECTL_BIN}" wait "secret/operator-upgrade-root-token" \
  -n "${TENANT_NAMESPACE}" \
  --for=create \
  --timeout=2m >/dev/null
"${KUBECTL_BIN}" rollout status "statefulset/operator-upgrade" \
  -n "${TENANT_NAMESPACE}" \
  --timeout=5m >/dev/null

cluster_uid="$("${KUBECTL_BIN}" get "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
statefulset_uid="$(
  "${KUBECTL_BIN}" get statefulset/operator-upgrade \
    -n "${TENANT_NAMESPACE}" \
    -o jsonpath='{.metadata.uid}'
)"
pvc_uid="$("${KUBECTL_BIN}" get "${PVC_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"

echo "Seeding OpenBao data before the operator handoff..." >&2
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/seed-data-job.yaml" >/dev/null
"${KUBECTL_BIN}" wait job/operator-upgrade-seed \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Complete \
  --timeout=5m >/dev/null

echo "Provisioning the Transit unseal backend for the Hardened profile..." >&2
inject_api_server_endpoint_ips "${api_server_endpoint_ips}" < "${FIXTURE_DIR}/transit-cluster.yaml" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
"${KUBECTL_BIN}" wait "${TRANSIT_CLUSTER_RESOURCE}" \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Available \
  --timeout=10m >/dev/null
"${KUBECTL_BIN}" wait secret/operator-upgrade-transit-root-token \
  -n "${TENANT_NAMESPACE}" \
  --for=create \
  --timeout=2m >/dev/null
"${KUBECTL_BIN}" rollout status statefulset/operator-upgrade-transit \
  -n "${TENANT_NAMESPACE}" \
  --timeout=5m >/dev/null
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/transit-config-job.yaml" >/dev/null
"${KUBECTL_BIN}" wait job/operator-upgrade-transit-config \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Complete \
  --timeout=5m >/dev/null
create_transit_credentials_secret

echo "Issuing External TLS material for the Hardened profile..." >&2
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/hardened-tls.yaml" >/dev/null
"${KUBECTL_BIN}" wait certificate/operator-upgrade-hardened-ca \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Ready \
  --timeout=3m >/dev/null
"${KUBECTL_BIN}" wait issuer/operator-upgrade-hardened-ca \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Ready \
  --timeout=3m >/dev/null
"${KUBECTL_BIN}" wait certificate/operator-upgrade-hardened-server \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Ready \
  --timeout=3m >/dev/null
create_external_tls_secrets

echo "Provisioning a signed, self-initialized Hardened cluster..." >&2
# The previous operator retains its historical publisher defaults. Apply the
# candidate helper only after the candidate operator owns the cluster.
HARDENED_INIT_IMAGE="${LEGACY_SEED_INIT_IMAGE}" E2E_CANDIDATE_PR="" render_hardened_fixture | \
  inject_api_server_endpoint_ips "${api_server_endpoint_ips}" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
wait_for_statefulset_init_image operator-upgrade-hardened "${LEGACY_SEED_INIT_IMAGE}"
wait_for_hardened_cluster
assert_resource_absent secret/operator-upgrade-hardened-root-token
assert_resource_absent secret/operator-upgrade-hardened-unseal-key

hardened_cluster_uid="$(
  "${KUBECTL_BIN}" get "${HARDENED_CLUSTER_RESOURCE}" \
    -n "${TENANT_NAMESPACE}" \
    -o jsonpath='{.metadata.uid}'
)"
hardened_statefulset_uid="$(
  "${KUBECTL_BIN}" get statefulset/operator-upgrade-hardened \
    -n "${TENANT_NAMESPACE}" \
    -o jsonpath='{.metadata.uid}'
)"
hardened_pvc_uids="$(pvc_uid_set operator-upgrade-hardened 3)"

echo "Seeding Hardened-profile data through self-initialized JWT auth..." >&2
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/hardened-seed-data-job.yaml" >/dev/null
"${KUBECTL_BIN}" wait job/operator-upgrade-hardened-seed \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Complete \
  --timeout=5m >/dev/null

render_migration_fixture() {
  local fixture="$1"
  awk -v target_namespace="${TENANT_NAMESPACE}" '
    $0 == "  namespace: openbao" { $0 = "  namespace: " target_namespace }
    { print }
    $0 == "spec:" { print "  paused: true" }
  ' "${fixture}"
}

echo "Migrating stored API fields under the legacy fixture seed operator..." >&2
render_migration_fixture "${MIGRATION_FIXTURE_DIR}/${MIGRATION_FROM_VERSION}-openbaocluster.yaml" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
migration_uid="$(
  "${KUBECTL_BIN}" get openbaocluster/api-stability-migration \
    -n "${TENANT_NAMESPACE}" \
    -o jsonpath='{.metadata.uid}'
)"
render_migration_fixture "${MIGRATION_FIXTURE_DIR}/${MIGRATION_TO_VERSION}-openbaocluster.yaml" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null

migration_json="$("${KUBECTL_BIN}" get openbaocluster/api-stability-migration -n "${TENANT_NAMESPACE}" -o json)"
jq -e '
  .spec.paused == true and
  .spec.tls.acme.domains == ["bao.example.com"] and
  (.spec.tls.acme | has("domain") | not) and
  .spec.runtime.restartAt == "2026-08-01T12:00:00Z" and
  (.spec.maintenance | has("restartAt") | not) and
  (.spec.upgrade | has("tokenSecretRef") | not)
' <<<"${migration_json}" >/dev/null

echo "Establishing published operator ${BOOTSTRAP_SOURCE_VERSION} before the candidate handoff..." >&2
# Helm owns the legacy schema but does not upgrade installed CRDs. Transfer
# schema ownership only for the reviewed baseline CRD bundle.
"${HELM_BIN}" show crds "${bootstrap_chart_archive}" | \
  "${KUBECTL_BIN}" apply --server-side --force-conflicts -f - >/dev/null
"${HELM_BIN}" upgrade openbao-operator "${bootstrap_chart_archive}" \
  --namespace "${OPERATOR_NAMESPACE}" \
  --set-string "image.repository=${BOOTSTRAP_MANAGER_IMAGE%@*}" \
  --set-string "image.digest=${BOOTSTRAP_MANAGER_IMAGE#*@}" \
  --set-string "operatorVersion=${BOOTSTRAP_SOURCE_VERSION}" \
  --set-string "helperImages.init=${BOOTSTRAP_INIT_IMAGE}" \
  --wait --timeout 5m >/dev/null
for deployment in openbao-operator-controller openbao-operator-provisioner; do
  "${KUBECTL_BIN}" rollout status "deployment/${deployment}" -n "${OPERATOR_NAMESPACE}" --timeout=5m >/dev/null
  assert_equal "Published baseline manager image does not match its reviewed digest" "${BOOTSTRAP_MANAGER_IMAGE}" \
    "$("${KUBECTL_BIN}" get "deployment/${deployment}" -n "${OPERATOR_NAMESPACE}" \
      -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}')"
done
HARDENED_INIT_IMAGE="${BOOTSTRAP_INIT_IMAGE}" E2E_CANDIDATE_PR="" render_hardened_fixture | \
  inject_api_server_endpoint_ips "${api_server_endpoint_ips}" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
for cluster_name in operator-upgrade operator-upgrade-transit operator-upgrade-hardened; do
  wait_for_statefulset_init_image "${cluster_name}" "${BOOTSTRAP_INIT_IMAGE}"
  "${KUBECTL_BIN}" wait "openbaocluster/${cluster_name}" -n "${TENANT_NAMESPACE}" \
    --for=condition=Available --timeout=10m >/dev/null
  replicas=1
  if [[ "${cluster_name}" == "operator-upgrade-hardened" ]]; then
    replicas=3
  fi
  DEFAULT_HARDENED_INIT_IMAGE="${BOOTSTRAP_INIT_IMAGE}" wait_for_baseline_pods "${cluster_name}" "${replicas}"
done
verify_baseline_data read-data-job.yaml operator-upgrade-bootstrap-read
verify_baseline_data hardened-read-data-job.yaml operator-upgrade-hardened-bootstrap-read
assert_equal "Development Cluster UID changed before the candidate handoff" "${cluster_uid}" \
  "$("${KUBECTL_BIN}" get "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Development PVC UID changed before the candidate handoff" "${pvc_uid}" \
  "$("${KUBECTL_BIN}" get "${PVC_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Hardened PVC UIDs changed before the candidate handoff" "${hardened_pvc_uids}" \
  "$(pvc_uid_set operator-upgrade-hardened 3)"
jq -n --arg version "${BOOTSTRAP_SOURCE_VERSION}" --arg manager "${BOOTSTRAP_MANAGER_IMAGE}" \
  --arg helper "${BOOTSTRAP_INIT_IMAGE}" \
  '{publishedBaseline: $version, managerImage: $manager, initImage: $helper, retainedData: "verified"}'

# Establish the actual runtime baseline with its published migration binary,
# chart and images. Candidate code never participates in this bootstrap.
migrate_to_published_baseline() {
  local state_dir="${WORK_DIR}/api-migration-state"
  local config_path="${WORK_DIR}/api-migration.json"
  local values_path="${WORK_DIR}/api-migration-values.yaml"
  local command_name

  echo "Migrating legacy fixtures to published baseline ${FROM_VERSION}..." >&2
  python3 "${ROOT_DIR}/hack/ci/operator-upgrade-baseline.py" migration-cli --output "${API_MIGRATION_BIN}"
  assert_equal "Published migration binary version differs from the baseline" "${FROM_VERSION}" \
    "$("${API_MIGRATION_BIN}" version)"
  ln -sf "$(command -v "${HELM_BIN}")" "${API_MIGRATION_BIN_DIR}/helm"
  ln -sf "$(command -v "${KUBECTL_BIN}")" "${API_MIGRATION_BIN_DIR}/kubectl"
  cat >"${values_path}" <<EOF
image:
  repository: "${BASELINE_MANAGER_IMAGE%@*}"
  digest: "${BASELINE_MANAGER_IMAGE#*@}"
operatorVersion: "${FROM_VERSION}"
helperImages:
  init: "${DEFAULT_HARDENED_INIT_IMAGE}"
EOF
  jq -n \
    --arg kubeconfig "${KUBECONFIG_PATH}" \
    --arg context "kind-${CLUSTER_NAME}" \
    --arg namespace "${OPERATOR_NAMESPACE}" \
    --arg source "${BOOTSTRAP_SOURCE_VERSION}" \
    --arg chart "${baseline_chart}" \
    --arg values "${values_path}" \
    '{kubeconfig: $kubeconfig, context: $context, release: "openbao-operator", operatorNamespace: $namespace,
      sourceVersion: $source, destinationChart: $chart, destinationValues: $values}' >"${config_path}"
  PATH="${API_MIGRATION_BIN_DIR}:${PATH}" "${API_MIGRATION_BIN}" plan \
    --state "${state_dir}" --config "${config_path}" --timeout 30m >&2
  for command_name in migrate commit; do
    PATH="${API_MIGRATION_BIN_DIR}:${PATH}" "${API_MIGRATION_BIN}" "${command_name}" \
      --state "${state_dir}" --timeout 30m >&2
  done
}

wait_for_workloads_settled
migrate_to_published_baseline
CLUSTER_KIND="openbaoclusters.${TARGET_GROUP}"
RESTORE_KIND="openbaorestores.${TARGET_GROUP}"
TENANT_KIND="openbaotenants.${TARGET_GROUP}"
CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade"
TRANSIT_CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade-transit"
HARDENED_CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade-hardened"
apply_published_hardened_fixture
for deployment in openbao-operator-controller openbao-operator-provisioner; do
  assert_equal "Published baseline manager image differs from the reviewed digest" "${BASELINE_MANAGER_IMAGE}" \
    "$("${KUBECTL_BIN}" get "deployment/${deployment}" -n "${OPERATOR_NAMESPACE}" \
      -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}')"
done
for cluster_name in operator-upgrade operator-upgrade-transit operator-upgrade-hardened; do
  wait_for_statefulset_init_image "${cluster_name}" "${DEFAULT_HARDENED_INIT_IMAGE}"
  replicas=1
  if [[ "${cluster_name}" == operator-upgrade-hardened ]]; then replicas=3; fi
  wait_for_baseline_pods "${cluster_name}" "${replicas}"
done
wait_for_workloads_settled
verify_baseline_data read-data-job.yaml operator-upgrade-baseline-read
verify_baseline_data hardened-read-data-job.yaml operator-upgrade-hardened-baseline-read
assert_equal "Development PVC changed during baseline bootstrap" "${pvc_uid}" \
  "$("${KUBECTL_BIN}" get "${PVC_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Hardened PVCs changed during baseline bootstrap" "${hardened_pvc_uids}" \
  "$(pvc_uid_set operator-upgrade-hardened 3)"
# API migration creates new custom resources and StatefulSets. Take the upgrade
# identity baseline only after published 0.7 reconciliation and data checks.
cluster_uid="$("${KUBECTL_BIN}" get "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
statefulset_uid="$("${KUBECTL_BIN}" get statefulset/operator-upgrade -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
hardened_cluster_uid="$("${KUBECTL_BIN}" get "${HARDENED_CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
hardened_statefulset_uid="$("${KUBECTL_BIN}" get statefulset/operator-upgrade-hardened -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
migration_uid="$("${KUBECTL_BIN}" get "${CLUSTER_KIND}/api-stability-migration" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
transit_cluster_uid="$("${KUBECTL_BIN}" get "${TRANSIT_CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
transit_statefulset_uid="$("${KUBECTL_BIN}" get statefulset/operator-upgrade-transit -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
transit_pvc_uids="$(pvc_uid_set operator-upgrade-transit 1)"
tenant_uid="$("${KUBECTL_BIN}" get "${TENANT_KIND}/openbao-upgrade-e2e" -n "${OPERATOR_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
legacy_root_uid="$("${KUBECTL_BIN}" get secret/operator-upgrade-root-token -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
legacy_unseal_uid="$("${KUBECTL_BIN}" get secret/operator-upgrade-unseal-key -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
jq -n --arg version "${FROM_VERSION}" --arg manager "${BASELINE_MANAGER_IMAGE}" \
  --arg helper "${DEFAULT_HARDENED_INIT_IMAGE}" \
  '{publishedBaseline: $version, managerImage: $manager, initImage: $helper, retainedData: "verified", apiGroup: "kubebao.org"}'

# target_manifest copies a fixture for the candidate. After an API group
# migration, manifests name kubebao.org, as the administrator converts them.
target_manifest() {
  local source_path="$1"
  local target_path
  target_path="${WORK_DIR}/target-$(basename "${source_path}")"

  cp "${source_path}" "${target_path}"
  "${API_MIGRATION_BIN}" convert --write "${target_path}" >/dev/null
  echo "${target_path}"
}

cp -R "${ROOT_DIR}/charts/openbao-operator" "${CANDIDATE_CHART}"
python3 - "${CANDIDATE_CHART}/Chart.yaml" "${TARGET_VERSION}" <<'PY'
import re
import sys
from pathlib import Path

chart_path = Path(sys.argv[1])
version = sys.argv[2]
contents = chart_path.read_text(encoding="utf-8")
contents = re.sub(r"(?m)^version:.*$", f"version: {version}", contents, count=1)
contents = re.sub(r"(?m)^appVersion:.*$", f"appVersion: {version}", contents, count=1)
chart_path.write_text(contents, encoding="utf-8")
PY

echo "Removing fields that the candidate no longer supports..." >&2
"${KUBECTL_BIN}" patch "${CLUSTER_KIND}/api-stability-migration" -n "${TENANT_NAMESPACE}" \
  --type=json -p '[{"op":"remove","path":"/spec/upgrade/jwtAuthRole"}]' >/dev/null

echo "Checking existing clusters before changing the CRDs..." >&2
(
  cd "${ROOT_DIR}"
  go run -mod=vendor ./cmd check-upgrade --kubeconfig "${KUBECONFIG_PATH}"
)

echo "Applying candidate CRDs before the Helm upgrade..." >&2
make build-crds >/dev/null
"${KUBECTL_BIN}" apply --server-side --force-conflicts -f "${ROOT_DIR}/dist/crds.yaml" >/dev/null
"${KUBECTL_BIN}" wait \
  --for=condition=Established \
  "crd/openbaoclusters.${TARGET_GROUP}" \
  "crd/openbaotenants.${TARGET_GROUP}" \
  "crd/openbaorestores.${TARGET_GROUP}" \
  --timeout=2m >/dev/null

echo "Upgrading the operator to candidate ${TARGET_VERSION}..." >&2
echo "Upgrade client: $("${HELM_BIN}" version --short)" >&2
"${HELM_BIN}" upgrade openbao-operator "${CANDIDATE_CHART}" \
  --namespace "${OPERATOR_NAMESPACE}" \
  --set-string image.repository=operator-upgrade.local/openbao-operator \
  --set-string "image.tag=${TARGET_VERSION}" \
  --set-string image.digest= \
  --set-string helperImages.init= \
  --set-string "operatorVersion=${TARGET_VERSION}" \
  --set-string 'controller.extraEnv[0].name=OPERATOR_INIT_IMAGE_REPOSITORY' \
  --set-string 'controller.extraEnv[0].value=operator-upgrade.local/openbao-init' \
  --wait \
  --timeout 5m >/dev/null

# The candidate's resources. Both groups' CRDs exist after a migration, so
# every name is qualified with the group.
CLUSTER_KIND="openbaoclusters.${TARGET_GROUP}"
RESTORE_KIND="openbaorestores.${TARGET_GROUP}"
TENANT_KIND="openbaotenants.${TARGET_GROUP}"
CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade"
TRANSIT_CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade-transit"
HARDENED_CLUSTER_RESOURCE="${CLUSTER_KIND}/operator-upgrade-hardened"

"${KUBECTL_BIN}" rollout status deployment/openbao-operator-controller \
  -n "${OPERATOR_NAMESPACE}" \
  --timeout=5m >/dev/null
"${KUBECTL_BIN}" rollout status deployment/openbao-operator-provisioner \
  -n "${OPERATOR_NAMESPACE}" \
  --timeout=5m >/dev/null

deployments_json="$(
  "${KUBECTL_BIN}" get deployment \
    -n "${OPERATOR_NAMESPACE}" \
    -l app.kubernetes.io/name=openbao-operator \
    -o json
)"
jq -e --arg image "${LOCAL_MANAGER_IMAGE}" --arg version "${TARGET_VERSION}" '
  .items as $items |
  ($items | length) == 2 and
  all($items[];
    all(.spec.template.spec.containers[];
      .image == $image and any(.env[]; .name == "OPERATOR_VERSION" and .value == $version)))
' <<<"${deployments_json}" >/dev/null

wait_for_statefulset_init_image operator-upgrade "${LOCAL_INIT_IMAGE}"
"${KUBECTL_BIN}" rollout status statefulset/operator-upgrade \
  -n "${TENANT_NAMESPACE}" \
  --timeout=10m >/dev/null
"${KUBECTL_BIN}" wait "${CLUSTER_RESOURCE}" \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Available \
  --timeout=10m >/dev/null

wait_for_statefulset_init_image operator-upgrade-transit "${LOCAL_INIT_IMAGE}"
"${KUBECTL_BIN}" rollout status statefulset/operator-upgrade-transit \
  -n "${TENANT_NAMESPACE}" \
  --timeout=10m >/dev/null
"${KUBECTL_BIN}" wait "${TRANSIT_CLUSTER_RESOURCE}" \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Available \
  --timeout=10m >/dev/null

echo "Reapplying the Hardened contract through candidate admission..." >&2
render_hardened_fixture >"${WORK_DIR}/hardened-cluster.yaml"
inject_api_server_endpoint_ips "${api_server_endpoint_ips}" \
  <"$(target_manifest "${WORK_DIR}/hardened-cluster.yaml")" | \
  "${KUBECTL_BIN}" apply -f - >/dev/null
wait_for_statefulset_init_image operator-upgrade-hardened "${HARDENED_INIT_IMAGE}"
wait_for_hardened_cluster

assert_cluster_continues "${CLUSTER_RESOURCE}" "${cluster_uid}"
assert_statefulset_continues operator-upgrade "${statefulset_uid}"
assert_equal "PVC UID changed during the operator upgrade" "${pvc_uid}" \
  "$("${KUBECTL_BIN}" get "${PVC_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_cluster_continues "${CLUSTER_KIND}/api-stability-migration" "${migration_uid}"
assert_cluster_continues "${HARDENED_CLUSTER_RESOURCE}" "${hardened_cluster_uid}"
assert_cluster_continues "${TRANSIT_CLUSTER_RESOURCE}" "${transit_cluster_uid}"
assert_statefulset_continues operator-upgrade-transit "${transit_statefulset_uid}"
assert_equal "Transit PVC UIDs changed during the operator upgrade" "${transit_pvc_uids}" \
  "$(pvc_uid_set operator-upgrade-transit 1)"
assert_equal "Tenant UID changed during the operator upgrade" "${tenant_uid}" \
  "$("${KUBECTL_BIN}" get "${TENANT_KIND}/openbao-upgrade-e2e" -n "${OPERATOR_NAMESPACE}" -o jsonpath='{.metadata.uid}')"

assert_statefulset_continues operator-upgrade-hardened "${hardened_statefulset_uid}"
# Later checks follow the Cluster the candidate owns.
cluster_uid="$("${KUBECTL_BIN}" get "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Hardened PVC UIDs changed during the operator upgrade" "${hardened_pvc_uids}" \
  "$(pvc_uid_set operator-upgrade-hardened 3)"
assert_resource_absent secret/operator-upgrade-hardened-root-token
assert_resource_absent secret/operator-upgrade-hardened-unseal-key

statefulset_json="$("${KUBECTL_BIN}" get statefulset/operator-upgrade -n "${TENANT_NAMESPACE}" -o json)"
jq -e --arg image "${LOCAL_INIT_IMAGE}" '
  any(.spec.template.spec.initContainers[]; .name == "bao-config-init" and .image == $image)
' <<<"${statefulset_json}" >/dev/null

hardened_statefulset_json="$(
  "${KUBECTL_BIN}" get statefulset/operator-upgrade-hardened \
    -n "${TENANT_NAMESPACE}" \
    -o json
)"
jq -e --arg image "${HARDENED_INIT_IMAGE}" '
  .spec.replicas == 3 and
  any(.spec.template.spec.initContainers[]; .name == "bao-config-init" and .image == $image)
' <<<"${hardened_statefulset_json}" >/dev/null

migration_json="$("${KUBECTL_BIN}" get "${CLUSTER_KIND}/api-stability-migration" -n "${TENANT_NAMESPACE}" -o json)"
jq -e '
  .spec.paused == true and
  .spec.tls.acme.domains == ["bao.example.com"] and
  (.spec.tls.acme | has("domain") | not) and
  .spec.runtime.restartAt == "2026-08-01T12:00:00Z" and
  (.spec.maintenance | has("restartAt") | not) and
  (.spec.upgrade | has("tokenSecretRef") | not)
' <<<"${migration_json}" >/dev/null

echo "Reading the pre-upgrade data through the reconciled workload..." >&2
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/read-data-job.yaml" >/dev/null
"${KUBECTL_BIN}" wait job/operator-upgrade-read \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Complete \
  --timeout=5m >/dev/null
assert_equal "OpenBao data changed during the operator upgrade" "preserved" \
  "$("${KUBECTL_BIN}" logs -n "${TENANT_NAMESPACE}" job/operator-upgrade-read | tr -d '\r\n')"

echo "Reading the Hardened pre-upgrade data through JWT auth and verified TLS..." >&2
"${KUBECTL_BIN}" apply -f "${FIXTURE_DIR}/hardened-read-data-job.yaml" >/dev/null
"${KUBECTL_BIN}" wait job/operator-upgrade-hardened-read \
  -n "${TENANT_NAMESPACE}" \
  --for=condition=Complete \
  --timeout=5m >/dev/null
assert_equal "Hardened OpenBao data changed during the operator upgrade" "preserved" \
  "$("${KUBECTL_BIN}" logs -n "${TENANT_NAMESPACE}" job/operator-upgrade-hardened-read | tr -d '\r\n')"

echo "Migrating the initialized legacy Hardened cluster to Target authentication..." >&2
KUBECTL="${KUBECTL_BIN}" OPENBAO_CLUSTER_RESOURCE="${CLUSTER_KIND}" \
  python3 "${ROOT_DIR}/hack/ci/operator-upgrade-jwt-migration.py"
assert_equal "Hardened PVC UIDs changed during JWT migration" "${hardened_pvc_uids}" \
  "$(pvc_uid_set operator-upgrade-hardened 3)"
assert_resource_absent secret/operator-upgrade-hardened-root-token

echo "Checking static restore-token labeling on the legacy Development cluster..." >&2
"${KUBECTL_BIN}" get "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" -o json | \
  jq -e --arg uid "${cluster_uid}" '.metadata.uid == $uid and
    (.spec.controllerJWTMode // "Shared") == "Shared" and
    (.spec.selfInit.enabled // false) == false' >/dev/null
"${KUBECTL_BIN}" apply -n "${TENANT_NAMESPACE}" \
  -f "$(target_manifest "${FIXTURE_DIR}/static-restore-token-guardrail.yaml")" >/dev/null
"${KUBECTL_BIN}" wait "${RESTORE_KIND}/operator-upgrade-static-token-guardrail" \
  -n "${TENANT_NAMESPACE}" --for=jsonpath='{.status.phase}'=Failed --timeout=2m >/dev/null
legacy_restore_json="$("${KUBECTL_BIN}" get "${RESTORE_KIND}/operator-upgrade-static-token-guardrail" \
  -n "${TENANT_NAMESPACE}" -o json)"
jq -e '.status.execution == null and any(.status.conditions[]?; .type == "RestoreConfigurationReady" and
  .status == "False" and .reason == "TokenSecretInvalid" and
  (.message | contains("openbao.org/cluster")))' <<<"${legacy_restore_json}" >/dev/null
"${KUBECTL_BIN}" get jobs -n "${TENANT_NAMESPACE}" -o json | \
  jq -e --arg uid "$(jq -r '.metadata.uid' <<<"${legacy_restore_json}")" \
    'all(.items[]; all(.metadata.ownerReferences[]?; .uid != $uid))' >/dev/null
jq -n --arg uid "${cluster_uid}" \
  '{legacyStaticRestoreGuardrail: "passed", clusterUID: $uid, restoreJobCreated: false}'
"${KUBECTL_BIN}" delete "${RESTORE_KIND}/operator-upgrade-static-token-guardrail" \
  -n "${TENANT_NAMESPACE}" --wait=true --timeout=2m >/dev/null

echo "Verifying retained legacy root-token and unseal-key custody..." >&2
"${KUBECTL_BIN}" delete "${CLUSTER_RESOURCE}" -n "${TENANT_NAMESPACE}" --wait=true --timeout=5m >/dev/null
for secret_name in operator-upgrade-root-token operator-upgrade-unseal-key; do
  "${KUBECTL_BIN}" get "secret/${secret_name}" -n "${TENANT_NAMESPACE}" -o json | \
    jq -e --arg uid "${cluster_uid}" '(.metadata.deletionTimestamp == null) and
      all(.metadata.ownerReferences[]?; .uid != $uid)' >/dev/null
done
assert_equal "Retained legacy root-token UID changed" "${legacy_root_uid}" \
  "$("${KUBECTL_BIN}" get secret/operator-upgrade-root-token -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Retained legacy unseal-key UID changed" "${legacy_unseal_uid}" \
  "$("${KUBECTL_BIN}" get secret/operator-upgrade-unseal-key -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"
assert_equal "Retained legacy PVC UID changed" "${pvc_uid}" \
  "$("${KUBECTL_BIN}" get "${PVC_RESOURCE}" -n "${TENANT_NAMESPACE}" -o jsonpath='{.metadata.uid}')"

echo "Exercising the upgraded provisioner with a new tenant..." >&2
"${KUBECTL_BIN}" apply -f "$(target_manifest "${FIXTURE_DIR}/post-upgrade-tenant.yaml")" >/dev/null
"${KUBECTL_BIN}" wait "${TENANT_KIND}/openbao-upgrade-post" \
  -n "${OPERATOR_NAMESPACE}" \
  --for=jsonpath='{.status.provisioned}'=true \
  --timeout=5m >/dev/null

echo "Operator upgrade E2E succeeded: ${FROM_VERSION} -> ${TARGET_VERSION}" >&2
