#!/usr/bin/env bash
# Extract each stable documentation line from its pinned git ref.
#
# The checked-out website/content tree is the `next` line. A stable line is the
# website/content/_index.md, website/content/docs/, and website/data/navigation.yaml
# files at the line's `sourceRef` in website/data/version_lines.yaml.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"
VERSION_DATA="${REPO_DIR}/website/data/version_lines.yaml"
OUT_DIR="${REPO_DIR}/website/release-lines"

# Print "<line> <sourceRef>" for every line that sets a sourceRef.
lines="$(awk '
  /^"[^"]+":$/ { line = substr($0, 2, length($0) - 3); next }
  line != "" && $1 == "sourceRef:" { ref = $2; gsub(/^"|"$/, "", ref); print line, ref }
' "${VERSION_DATA}")"

rm -rf "${OUT_DIR}"
mkdir -p "${OUT_DIR}/data"

status=0
while read -r line ref; do
  [[ -n "${line}" ]] || continue
  if ! commit="$(git -C "${REPO_DIR}" rev-parse --verify --quiet "${ref}^{commit}")"; then
    echo "Documentation line ${line}: source ref ${ref} not found. Fetch it with 'git fetch origin --tags'." >&2
    status=1
    continue
  fi
  line_dir="${OUT_DIR}/${line}"
  mkdir -p "${line_dir}"
  git -C "${REPO_DIR}" archive "${commit}" \
    website/content/_index.md website/content/docs website/data/navigation.yaml |
    tar -x -C "${line_dir}"
  mv "${line_dir}/website/content" "${line_dir}/content"
  mv "${line_dir}/website/data/navigation.yaml" "${OUT_DIR}/data/navigation_${line//./_}.yaml"
  rm -rf "${line_dir}/website"
  echo "Documentation line ${line}: ${ref} (${commit:0:12})"

  # Hugo cannot read Git history for extracted files. Look up each page at
  # the pinned commit without changing its Markdown or using the build date.
  if [[ "$(git -C "${REPO_DIR}" rev-parse --is-shallow-repository)" == true ]]; then
    echo "Skipping page dates for ${line} because the checkout has incomplete history."
    continue
  fi
  python3 - "${REPO_DIR}" "${line_dir}/content" "${commit}" > "${OUT_DIR}/data/lastmod_${line//./_}.json" <<'PY'
import json
from pathlib import Path
import subprocess
import sys

repo, content, commit = sys.argv[1:]
dates = {}
for page in Path(content).rglob("*.md"):
    path = page.relative_to(content).as_posix()
    dates[path] = subprocess.check_output(
        ["git", "--literal-pathspecs", "log", "-1", "--format=%cI", commit, "--", "website/content/" + path],
        cwd=repo, text=True,
    ).strip()
json.dump(dates, sys.stdout, sort_keys=True)
PY
done <<<"${lines}"

exit "${status}"
