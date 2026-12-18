#!/usr/bin/env bash
# Release selects this bundle by candidate run ID and a fixed artifact name.
# A retry must not change the bytes a concurrent release will download.
set -euo pipefail

name="${1:?expected a release artifact name}"
[[ "${name}" == release-candidate && "${GITHUB_RUN_ATTEMPT}" =~ ^[1-9][0-9]*$ ]] || exit 1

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
  # A failed or cancelled step can have completed its upload. Require proof
  # that earlier producers skipped it. Ignore this attempt's pending steps.
  if ! gh api --paginate "${run}/jobs?filter=all&per_page=100" |
    jq -se --argjson attempt "${GITHUB_RUN_ATTEMPT}" '
      [.[].jobs[]] |
      all(.[]; (.run_attempt | type == "number") and (.name | type == "string")) and
      ([.[] | .run_attempt | select(. < $attempt)] | unique) == [range(1; $attempt)] and
      all(.[] | select(.run_attempt < $attempt and .name == "Verify Byte Reproducibility");
        .status == "completed" and .conclusion != "success" and
        ((.conclusion == "skipped" and .steps == []) or
         ([.steps[]? | select(.name == "Upload qualified candidate payloads") | .conclusion] == ["skipped"])))' >/dev/null; then
    echo "Cannot confirm that ${name} has never been uploaded in this run." >&2
    exit 1
  fi
  echo "upload=true" >> "${GITHUB_OUTPUT}"
  exit 0
fi

retained="$(mktemp -d)"
trap 'rm -rf "${retained}"' EXIT
gh run download "${GITHUB_RUN_ID}" --repo "${GITHUB_REPOSITORY}" --name "${name}" --dir "${retained}"
if ! diff -qr "${retained}" dist/candidate; then
  echo "The new ${name} differs from the retained artifact. Investigate before starting a new run." >&2
  exit 1
fi
echo "Reusing the identical ${name} from run ${GITHUB_RUN_ID}."
echo "upload=false" >> "${GITHUB_OUTPUT}"
