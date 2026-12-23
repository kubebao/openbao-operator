#!/usr/bin/env bash
# Run only in CI Measurement. The required graph has already finished.
set -euo pipefail
artifacts="${1:?expected artifact directory}"
out="$artifacts/change-plan"
mkdir -p "$out"
trap 'echo "Advisory CI comparison failed. See the comparison step and change plan artifact." >> "$GITHUB_STEP_SUMMARY"' ERR

export CI_PLAN_MODE=committed CI_PLAN_EVENT="$GITHUB_EVENT_NAME"
export CI_PLAN_HEAD="" CI_PLAN_BASE="" CI_PLAN_LABELS="" CI_PLAN_MANUAL="" CI_PLAN_FORK=false
case "$CI_PLAN_EVENT" in
  pull_request)
    CI_PLAN_HEAD=$(jq -er '.pull_request.head.sha | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    CI_PLAN_BASE=$(jq -er '.pull_request.base.sha | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    head_repo=$(jq -er '.pull_request.head.repo.full_name | select(length > 0)' "$GITHUB_EVENT_PATH")
    if [[ "$head_repo" != "$GITHUB_REPOSITORY" ]]; then CI_PLAN_FORK=true; fi
    CI_PLAN_LABELS=$(jq -er '[.pull_request.labels[].name | ascii_downcase |
      select(test("^ci:(full-e2e|backup|upgrade|hardened|seal)$"))] | join(",")' "$GITHUB_EVENT_PATH")
    ;;
  merge_group)
    # The target can advance between the initial checkout and this comparison.
    # Replay the range that change detection recorded for this group.
    CI_PLAN_BASE=$(cat "$artifacts/ci-routing/queue-base")
    event_base=$(jq -er '.merge_group.base_sha | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    [[ "$CI_PLAN_BASE" =~ ^[0-9a-f]{40}$ && "$event_base" != "$GITHUB_SHA" ]]
    git merge-base --is-ancestor "$CI_PLAN_BASE" "$event_base"
    git merge-base --is-ancestor "$event_base" "$GITHUB_SHA"
    ;;
  push)
    CI_PLAN_BASE=$(jq -er '.before | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    # Match Detect Changes when the previous tip is no longer reachable from a branch.
    if [[ ! "$CI_PLAN_BASE" =~ ^0+$ ]] && ! git cat-file -e "${CI_PLAN_BASE}^{commit}" 2>/dev/null; then
      git fetch --no-tags --depth=1 origin "$CI_PLAN_BASE"
      git cat-file -e "${CI_PLAN_BASE}^{commit}"
    fi
    ;;
  workflow_dispatch)
    CI_PLAN_MANUAL=$(jq -er '
      .inputs | select((.expected_head_sha // "") == "" or .expected_head_sha == env.GITHUB_SHA) |
      [to_entries[] | select(.key | startswith("force_")) |
        if .value == "true" then .key | ltrimstr("force_") | rtrimstr("_e2e")
        elif .value == "false" then empty else error("invalid manual input") end] | join(",")
    ' "$GITHUB_EVENT_PATH")
    ;;
  *) exit 1 ;;
esac
test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
make --no-print-directory ci-plan > "$out/plan.json"

# A failed-job rerun can inherit an older artifact with the same name and SHA.
# Require successful producers in this attempt before claiming parity.
matrix="$artifacts/e2e-plan/matrix.json"
jq -e --slurpfile expected "$artifacts/ci-routing/expected-checks.json" --arg sha "$GITHUB_SHA" --arg attempt "$GITHUB_RUN_ATTEMPT" '
  def fresh($name): [.jobs[] | select(.name == $name)] |
    length == 1 and .[0].conclusion == "success" and (.[0].reusedFromPreviousAttempt | not);
  .expectedChecks == $expected[0].checks and
  .testedSHA == $sha and (.run.run_attempt | tostring) == $attempt and fresh("Detect Changes") and
  (if .expectedChecks["e2e-matrix"] then fresh("Plan E2E Matrix") else true end)
' "$artifacts/ci-measurements/summary.json" >/dev/null || {
  echo "Missing, inconsistent or reused CI results. Cannot compare this attempt." | tee -a "$GITHUB_STEP_SUMMARY" >&2
  exit 1
}

jq -S '{routing, expected, lanes}' "$out/plan.json" > "$out/preview.json"
if jq -e '.checks["e2e-matrix"]' "$artifacts/ci-routing/expected-checks.json" >/dev/null; then
  jq -e '[.include[] | {id, pr_scope, label_filter, expected_case_ids}] | select(length > 0)' "$matrix" > "$out/lanes.json"
else
  test ! -e "$matrix"
  echo '[]' > "$out/lanes.json"
fi
jq -eS -s 'select(length == 3) | {routing: .[0], expected: .[1], lanes: .[2]}' "$artifacts/ci-routing/routing.json" \
  "$artifacts/ci-routing/expected-checks.json" "$out/lanes.json" > "$out/recorded.json"
diff -u "$out/recorded.json" "$out/preview.json" | tee "$out/comparison.diff"
echo "The committed CI preview matches the recorded routes, job expectations and E2E scenarios." >> "$GITHUB_STEP_SUMMARY"
