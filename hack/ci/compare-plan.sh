#!/usr/bin/env bash
# Run only in CI Measurement. The required graph has already finished.
set -euo pipefail
artifacts="${1:?expected artifact directory}"
out="$artifacts/change-plan"
mkdir -p "$out"
trap 'echo "Advisory CI comparison failed. See the comparison step and change plan artifact." >> "$GITHUB_STEP_SUMMARY"' ERR

export CI_PLAN_MODE=committed CI_PLAN_EVENT="$GITHUB_EVENT_NAME"
export CI_PLAN_HEAD="" CI_PLAN_BASE="" CI_PLAN_LABELS="" CI_PLAN_MANUAL="" CI_PLAN_FORK=false CI_PLAN_GROUP=""
export CI_PLAN_DRAFT=false
case "$CI_PLAN_EVENT" in
  pull_request)
    CI_PLAN_HEAD=$(jq -er '.pull_request.head.sha | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    CI_PLAN_BASE=$(jq -er '.pull_request.base.sha | select(test("^[a-f0-9]{40}$"))' "$GITHUB_EVENT_PATH")
    head_repo=$(jq -er '.pull_request.head.repo.full_name | select(length > 0)' "$GITHUB_EVENT_PATH")
    if [[ "$head_repo" != "$GITHUB_REPOSITORY" ]]; then CI_PLAN_FORK=true; fi
    CI_PLAN_DRAFT=$(jq -r '.pull_request.draft == true' "$GITHUB_EVENT_PATH")
    CI_PLAN_LABELS=$(jq -er '[.pull_request.labels[].name | ascii_downcase |
      select(test("^ci:(full-e2e|backup|upgrade|hardened|seal)$"))] | join(",")' "$GITHUB_EVENT_PATH")
    ;;
  merge_group)
    # The target branch can advance during the run. Use the members and the target that change detection recorded.
    CI_PLAN_GROUP="$(cd "$artifacts" && pwd)/ci-routing/group.json"
    CI_PLAN_BASE=$(jq -er --slurpfile event "$GITHUB_EVENT_PATH" '
      select(.base == $event[0].merge_group.base_sha and .head == $event[0].merge_group.head_sha and .head == env.GITHUB_SHA) |
      .target | select(test("^[a-f0-9]{40}$"))' "$CI_PLAN_GROUP")
    # Squash commits do not contain the heads of the PRs, so a new checkout lacks them.
    jq -er '.members[].head | if test("^[a-f0-9]{40}$") then . else error("invalid head") end' "$CI_PLAN_GROUP" > "$out/group-heads"
    while IFS= read -r head; do
      git cat-file -e "${head}^{commit}" 2>/dev/null || git fetch --no-tags origin "$head"
      git cat-file -e "${head}^{commit}"
    done < "$out/group-heads"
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
# The results step runs only if plan.json exists, so publish it only when it is complete.
rm -f "$out/plan.json"
status=0
make --no-print-directory ci-plan CI_PLAN_MATCHER=shell > "$out/plan.partial" 2> "$out/preview.log" || status=$?
if ((status != 0)); then
  cat "$out/preview.log" >&2
  rm -f "$out/plan.partial"
  reason=$(sed -n 's/^ci_checks: /    /p' "$out/preview.log")
  {
    echo "The shell preview failed, so neither the CI routing nor the planned results were compared."
    echo
    # Without a ci_checks reason, name the log. Its other lines are not safe to show as Markdown.
    if [[ -n "$reason" ]]; then
      printf '%s\n' "$reason"
    elif [[ -s "$out/preview.log" ]]; then
      echo "\`make ci-plan\` stopped with exit status $status. See \`preview.log\` in the" \
        "\`ci-change-plan-$GITHUB_RUN_ATTEMPT\` artifact."
    else
      echo "\`make ci-plan\` stopped with exit status $status and no error output. Check out \`$GITHUB_SHA\`" \
        "and repeat the preview with all inputs of the original event. Use \`CI_PLAN_MODE=committed\` and the" \
        "original \`CI_PLAN_EVENT\`. For a pull request, also reuse \`CI_PLAN_BASE\`, \`CI_PLAN_HEAD\`," \
        "\`CI_PLAN_FORK\`, \`CI_PLAN_DRAFT\` and \`CI_PLAN_LABELS\`."
    fi
  } | tee -a "$GITHUB_STEP_SUMMARY" >&2
  exit 1
fi
cat "$out/preview.log" >&2
mv "$out/plan.partial" "$out/plan.json"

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

if jq -e '.checks["e2e-matrix"]' "$artifacts/ci-routing/expected-checks.json" >/dev/null; then
  jq -e '.include | select(length > 0)' "$matrix" > "$out/lanes.json"
else
  test ! -e "$matrix"
  echo '[]' > "$out/lanes.json"
fi
jq -eS -s 'select(length == 3) | {routing: .[0], expected: .[1], lanes: .[2]}' "$artifacts/ci-routing/routing.json" \
  "$artifacts/ci-routing/expected-checks.json" "$out/lanes.json" > "$out/recorded.json"
jq -S '{routing, expected, lanes}' "$out/plan.json" > "$out/preview.json"
matched=true
mismatch() {
  echo "$1" | tee -a "$GITHUB_STEP_SUMMARY" >&2
  matched=false
}
diff -u "$out/recorded.json" "$out/preview.json" | tee "$out/comparison.diff" ||
  mismatch "The shell preview differs from the recorded CI plan."
# The shell matcher drives CI. Plan the same inputs independently with the Go matcher.
if make --no-print-directory ci-plan CI_PLAN_MATCHER=go > "$out/go-plan.json"; then
  jq -S '{routing, expected, lanes}' "$out/go-plan.json" > "$out/go-preview.json"
  diff -u "$out/recorded.json" "$out/go-preview.json" | tee -a "$out/comparison.diff" ||
    mismatch "The Go preview differs from the recorded CI plan."
else
  echo "The Go matcher did not produce a plan." >> "$out/comparison.diff"
  mismatch "The Go matcher did not produce a plan."
fi
test "$matched" = true
echo "The shell and Go previews match the recorded routes, job expectations and complete E2E matrix." >> "$GITHUB_STEP_SUMMARY"
