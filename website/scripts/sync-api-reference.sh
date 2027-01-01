#!/usr/bin/env bash
# Split the generated API reference into one Hugo page per resource.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
SOURCE="${REPO_DIR}/website/generated/api-reference.md"
OUTPUT_DIR="${REPO_DIR}/website/content/docs/reference/api"
MODE="write"

case "${1:-}" in
  "") ;;
  --check) MODE="check" ;;
  *) echo "usage: $0 [--check]" >&2; exit 2 ;;
esac

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

generate_page() {
  local value="$1"
  local title="$2"
  local description="$3"
  local weight="$4"
  local body_path="${TMP_DIR}/${value}.body.md"
  local page_path="${TMP_DIR}/${value}.md"

  awk -v marker="<!-- BEGIN RESOURCE ${value}" -v end_marker="<!-- END RESOURCE -->" -v resource="${value}" '
    index($0, marker) == 1 { in_resource = 1; next }
    in_resource && $0 == end_marker { found_end = 1; exit }
    in_resource {
      line = $0
      gsub(/https:\/\/openbao.org\/api-docs\/system\/policies-acl\//, "https://openbao.org/api-docs/system/policy/", line)
      gsub(/https:\/\/openbao.org\/docs\/configuration\/seal\/static-key\//, "https://openbao.org/docs/configuration/seal/static/", line)
      gsub(/\"https:\/\/acme-v02.api.letsencrypt.org\/directory\"/, "`https://acme-v02.api.letsencrypt.org/directory`", line)
      while (match(line, /https?:\/\/[^[:space:]|<]*&lt;[^[:space:]|<]*&gt;/)) {
        url = substr(line, RSTART, RLENGTH)
        gsub(/&lt;/, "<", url)
        gsub(/&gt;/, ">", url)
        line = substr(line, 1, RSTART - 1) "`" url "`" substr(line, RSTART + RLENGTH)
      }
      if (resource == "openbaocluster") {
        gsub(/\[RestoreSource\]\(#restoresource\)/, "[RestoreSource](../openbaorestore/#restoresource)", line)
        gsub(/\[OpenBaoRestoreSpec\]\(#openbaorestorespec\)/, "[OpenBaoRestoreSpec](../openbaorestore/#openbaorestorespec)", line)
      }
      if (resource == "openbaorestore") {
        gsub(/\[AuditFileStorageConfig\]\(#auditfilestorageconfig\)/, "[AuditFileStorageConfig](../openbaocluster/#auditfilestorageconfig)", line)
        gsub(/\[AuditDevice\]\(#auditdevice\)/, "[AuditDevice](../openbaocluster/#auditdevice)", line)
        gsub(/\[SelfInitAuditDevice\]\(#selfinitauditdevice\)/, "[SelfInitAuditDevice](../openbaocluster/#selfinitauditdevice)", line)
        gsub(/\[OpenBaoConfiguration\]\(#openbaoconfiguration\)/, "[OpenBaoConfiguration](../openbaocluster/#openbaoconfiguration)", line)
        gsub(/\[ReadReplicaTemplateConfig\]\(#readreplicatemplateconfig\)/, "[ReadReplicaTemplateConfig](../openbaocluster/#readreplicatemplateconfig)", line)
        gsub(/\[BackupSchedule\]\(#backupschedule\)/, "[BackupSchedule](../openbaocluster/#backupschedule)", line)
        gsub(/\[OpenBaoClusterSpec\]\(#openbaoclusterspec\)/, "[OpenBaoClusterSpec](../openbaocluster/#openbaoclusterspec)", line)
        gsub(/\[RestoreTest\]\(#restoretest\)/, "[RestoreTest](../openbaocluster/#restoretest)", line)
        gsub(/\[UnsealConfig\]\(#unsealconfig\)/, "[UnsealConfig](../openbaocluster/#unsealconfig)", line)
      }
      print line
    }
    END {
      if (!in_resource || !found_end) {
        exit 42
      }
    }
  ' "${SOURCE}" > "${body_path}"

  {
    printf '%s\n' '---'
    printf 'title: %s\n' "${title}"
    printf 'description: %s\n' "${description}"
    printf 'weight: %s\n' "${weight}"
    printf '%s\n' 'verifiedBy:'
    printf '%s\n' '  - api/v1alpha1' '  - website/generated/api-reference.md'
    printf '%s\n\n' '---'
    printf '%s\n\n' '{{< callout type="note" title="Generated reference" >}}'
    # shellcheck disable=SC2016 # Markdown backticks are literal.
    printf '%s\n' 'This page is generated from the `api/v1alpha1` Go types.'
    printf '%s\n\n' '{{< /callout >}}'
    cat "${body_path}"
  } > "${page_path}"

  perl -0pi -e 's/\n+\z/\n/' "${page_path}"
}

generate_page "openbaocluster" "OpenBaoCluster API" "Fields, defaults, and validation for the OpenBaoCluster API." 1
generate_page "openbaorestore" "OpenBaoRestore API" "Fields, defaults, and validation for the OpenBaoRestore API." 2
generate_page "openbaotenant" "OpenBaoTenant API" "Fields, defaults, and validation for the OpenBaoTenant API." 3

generate_page "openbaocluster" "OpenBaoCluster API" "Fields, defaults, and validation for the OpenBaoCluster API." 1
generate_page "openbaorestore" "OpenBaoRestore API" "Fields, defaults, and validation for the OpenBaoRestore API." 2
generate_page "openbaotenant" "OpenBaoTenant API" "Fields, defaults, and validation for the OpenBaoTenant API." 3

status=0
for value in openbaocluster openbaorestore openbaotenant; do
  generated_path="${TMP_DIR}/${value}.md"
  destination_path="${OUTPUT_DIR}/${value}.md"
  if [[ "${MODE}" == "check" ]]; then
    if [[ ! -f "${destination_path}" ]] || ! cmp -s "${generated_path}" "${destination_path}"; then
      echo "Hugo API reference is out of date: ${destination_path}. Run 'make api-reference'." >&2
      status=1
    fi
    continue
  fi
  mkdir -p "${OUTPUT_DIR}"
  cp "${generated_path}" "${destination_path}"
done

exit "${status}"
