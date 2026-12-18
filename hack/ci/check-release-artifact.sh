#!/usr/bin/env bash
# A consumer can start after this workflow has already begun another attempt.
# Keep its (run ID, artifact name) reference stable across producer retries.
set -euo pipefail

name="${1:?expected a release artifact name}"
case "${name}" in
  release-candidate)
    source_path=dist/candidate
    producer="Verify Byte Reproducibility"
    upload_step="Upload qualified candidate payloads"
    ;;
  release-reproducibility-report)
    source_path=dist/reproducibility-report.md
    producer="Package Release Payloads"
    upload_step="Upload reproducibility report"
    ;;
  *) echo "Unexpected release artifact name" >&2; exit 1 ;;
esac

if [[ "${GITHUB_RUN_ATTEMPT}" == 1 ]]; then
  echo "upload=true" >> "${GITHUB_OUTPUT}"
  exit 0
fi

run="repos/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}"
state="$(
  gh api "${run}/artifacts?name=${name}" |
    jq -er --arg name "${name}" '
      if .total_count == 0 and .artifacts == [] then "absent"
      elif .total_count == 1 and (.artifacts | length) == 1
           and .artifacts[0].name == $name and .artifacts[0].expired == false then "retained"
      else error("Expected a single, unexpired " + $name + " or no previous upload") end'
)"

if [[ "${state}" == absent ]]; then
  # A previous attempt may have failed before producing the artifact. Do not
  # recreate a deleted or expired upload that another workflow may have selected.
  if ! gh api --paginate "${run}/jobs?filter=all&per_page=100" |
    jq -se --arg job "${producer}" --arg step "${upload_step}" '
      [.[].jobs[]] | length > 0 and
      all(.[];
        (.name | type == "string") and
        (.name != $job or .conclusion != "success") and
        all(.steps[]?; .name != $step or .conclusion != "success"))' >/dev/null; then
    echo "Cannot confirm that ${name} has never been uploaded in this run." >&2
    exit 1
  fi
  echo "upload=true" >> "${GITHUB_OUTPUT}"
  exit 0
fi

retained="$(mktemp -d)"
trap 'rm -rf "${retained}"' EXIT
gh run download "${GITHUB_RUN_ID}" --repo "${GITHUB_REPOSITORY}" --name "${name}" --dir "${retained}"
previous="${retained}"
if [[ "${name}" == release-reproducibility-report ]]; then
  previous="${retained}/reproducibility-report.md"
fi
if ! diff -qr "${previous}" "${source_path}"; then
  echo "The new ${name} differs from the retained artifact. Investigate before starting a new run." >&2
  exit 1
fi
echo "Reusing the identical ${name} from run ${GITHUB_RUN_ID}."
echo "upload=false" >> "${GITHUB_OUTPUT}"
