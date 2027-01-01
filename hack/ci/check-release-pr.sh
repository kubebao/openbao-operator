#!/usr/bin/env bash
# Check that a release PR may merge, and print the head commit that passed. The changed paths come from stdin.
#
# Release PR Gate runs this for the PR, and Release Group Gate runs it again for the merge group with that PR.

set -euo pipefail

: "${REPO:?REPO is required (owner/repo)}"
: "${PR_NUMBER:?PR_NUMBER is required}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REQUIRED_LABEL="release:ready"
REQUIRED_APPROVER="dc-tec"

# The release PR must not change the workflows, scripts, or tests that qualify it.
bash "${SCRIPT_DIR}/check-release-pr-files.sh"

labels="$(gh api "repos/${REPO}/issues/${PR_NUMBER}/labels" --paginate --jq '.[].name')"
if ! grep -Fx -- "${REQUIRED_LABEL}" <<<"${labels}" >/dev/null; then
  echo "Missing required label '${REQUIRED_LABEL}' on release PR." >&2
  echo "Add it when the PR is ready to be merged." >&2
  exit 1
fi

# Require the designated release manager's latest review to approve the
# current head commit. Environment approval does not replace PR review.
pr_json="$(gh api "repos/${REPO}/pulls/${PR_NUMBER}")"
head_sha="$(jq -er '.head.sha' <<<"${pr_json}")"
reviews="$(gh api "repos/${REPO}/pulls/${PR_NUMBER}/reviews" --paginate --jq '.[]')"
latest_review="$(
  jq -sc \
    --arg required_approver "${REQUIRED_APPROVER}" \
    '[.[] | select(.user.login == $required_approver)]
     | sort_by(.submitted_at // "", .id // 0)
     | last // {}' \
    <<<"${reviews}"
)"
review_state="$(jq -r '.state // ""' <<<"${latest_review}")"
review_commit="$(jq -r '.commit_id // ""' <<<"${latest_review}")"
if [[ "${review_state}" != "APPROVED" || "${review_commit}" != "${head_sha}" ]]; then
  echo "Missing current-head approval from '${REQUIRED_APPROVER}' on release PR." >&2
  echo "Expected APPROVED review for ${head_sha}; got state='${review_state}' commit='${review_commit}'." >&2
  exit 1
fi

# Require the full release profile to have passed for this exact head.
if ! run_id="$(HEAD_SHA="${head_sha}" bash "${SCRIPT_DIR}/find-release-candidate-run.sh")"; then
  echo "Reapply '${REQUIRED_LABEL}' after the Release Candidate workflow passes to re-evaluate this gate." >&2
  exit 1
fi

echo "Release PR gate satisfied. Qualified by Release Candidate run ${run_id}." >&2
echo "${head_sha}"
