#!/usr/bin/env bash
# Require a human environment approval for this immutable workflow run.
set -euo pipefail

: "${REPO:?REPO is required}"
: "${RUN_ID:?RUN_ID is required}"
: "${ENVIRONMENT_NAME:?ENVIRONMENT_NAME is required}"
REQUIRED_APPROVER="${REQUIRED_APPROVER:-dc-tec}"

[[ "${RUN_ID}" =~ ^[0-9]+$ ]] || { echo "RUN_ID must be numeric" >&2; exit 1; }
case "${ENVIRONMENT_NAME}" in
  release-candidate|release-publish) ;;
  *) echo "unknown release approval environment" >&2; exit 1 ;;
esac

# A workflow can create an unprotected environment automatically. Its job
# succeeding is therefore insufficient: require the actual review history.
reviews="$(gh api "repos/${REPO}/actions/runs/${RUN_ID}/approvals")"
if jq -e --arg environment "${ENVIRONMENT_NAME}" --arg approver "${REQUIRED_APPROVER}" '
  any(.[]; .state == "approved" and .user.login == $approver and .user.type == "User"
      and any(.environments[]; .name == $environment))
' <<<"${reviews}" >/dev/null; then
  echo "${ENVIRONMENT_NAME} approved by ${REQUIRED_APPROVER} for run ${RUN_ID}."
  exit 0
fi

# A downstream-only retry can have empty review history even though its retained
# authorization job verified a real human approval. Only candidate discovery may
# reuse that proof. Authorization jobs themselves always require live history.
# Never infer approval from the environment job merely starting or succeeding:
# its named review-history check must also have succeeded in a prior attempt.
if [[ "${ALLOW_PRIOR_ATTEMPT_APPROVAL:-false}" == true &&
      "${ENVIRONMENT_NAME}" == release-candidate && "${REQUIRED_APPROVER}" == dc-tec &&
      "${HEAD_SHA:-}" =~ ^[0-9a-f]{40}$ ]] && jq -e '. == []' <<<"${reviews}" >/dev/null; then
  run="$(gh api "repos/${REPO}/actions/runs/${RUN_ID}")"
  if jq -e --arg repo "${REPO}" --arg sha "${HEAD_SHA}" --argjson id "${RUN_ID}" '
    .id == $id and .head_sha == $sha and .head_repository.full_name == $repo and
    .path == ".github/workflows/release-candidate.yml" and .event == "pull_request" and
    .status == "completed" and .conclusion == "success" and
    (.run_attempt | type == "number" and . > 1 and . <= 100 and floor == .)
  ' <<<"${run}" >/dev/null; then
    attempt="$(jq -r '.run_attempt - 1' <<<"${run}")"
    while ((attempt >= 1)); do
      jobs="$(gh api --paginate "repos/${REPO}/actions/runs/${RUN_ID}/attempts/${attempt}/jobs?per_page=100")"
      if jq -se '
        any(.[].jobs[];
          .name == "Approve Candidate Publication" and .conclusion == "success" and
          any(.steps[]; .name == "Require release manager approval" and .conclusion == "success"))
      ' <<<"${jobs}" >/dev/null; then
        echo "release-candidate retained verified approval in attempt ${attempt} of run ${RUN_ID}."
        exit 0
      fi
      attempt=$((attempt - 1))
    done
  fi
fi

echo "${ENVIRONMENT_NAME} requires an approval from ${REQUIRED_APPROVER} for run ${RUN_ID}" >&2
echo "Rerun the protected approval job and approve it again if no verified prior-attempt proof remains." >&2
exit 1
