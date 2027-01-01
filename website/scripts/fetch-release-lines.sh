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
history_args=("${REPO_DIR}" "${1:-}")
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
  history_args+=("${line}=${commit}")
  echo "Documentation line ${line}: ${ref} (${commit:0:12})"
done <<<"${lines}"
[[ "${status}" == 0 ]] || exit "${status}"

if [[ "$(git -C "${REPO_DIR}" rev-parse --is-shallow-repository)" == true ]]; then
  echo "Skipping extracted page dates and Markdown revisions because the checkout has incomplete history."
  exit 0
fi

python3 - "${history_args[@]}" <<'PY'
import json
from pathlib import Path
import subprocess
import sys

repo, mode, *pins = sys.argv[1:]
site = Path(repo) / "website"
output = site / "release-lines"


def git(*args):
    return subprocess.check_output(["git", "--literal-pathspecs", *args], cwd=repo, text=True)


def write_data(kind, line, entries):
    path = output / "data" / f"{kind}_{line.replace('.', '_')}.json"
    path.write_text(json.dumps(entries, sort_keys=True) + "\n")


# Hugo has no Git history for extracted files. Look up dates at the resolved pin.
for pin in pins:
    line, commit = pin.split("=", 1)
    content = output / line / "content"
    dates = {}
    for page in content.rglob("*.md"):
        path = page.relative_to(content).as_posix()
        dates[path] = git("log", "-1", "--format=%cI", commit, "--", "website/content/" + path).strip()
    write_data("lastmod", line, dates)

# The shared Markdown layout reads page revisions from Hugo data. A live
# preview can change after startup, so it cannot claim a committed revision.
if mode == "--serve":
    sys.exit(0)

# Report the last commit only for pages that still match its contents.
roots = {"next": "website/content"}
for snapshot in (site / "snapshots").glob("*"):
    if (snapshot / "docs").is_dir():
        roots[snapshot.name] = snapshot.relative_to(repo).as_posix()

for line, root in roots.items():
    docs = root + "/docs"
    tracked = git("ls-tree", "-r", "--name-only", "-z", "HEAD", "--", docs).split("\0")
    changed = set(git("diff", "--name-only", "-z", "HEAD", "--", docs).split("\0"))
    revisions = {}
    for name in tracked:
        if not name.endswith(".md") or name in changed:
            continue
        path = name.removeprefix(root + "/")
        revisions[path] = git("log", "-1", "--format=%H", "HEAD", "--", name).strip()
    write_data("revisions", line, revisions)
PY
