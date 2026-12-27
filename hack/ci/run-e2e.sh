#!/usr/bin/env bash
set -euo pipefail

target="${1:-test-e2e-ci}"
case "${target}" in
  test-e2e) action="create and clean up a new Kind cluster" ;;
  test-e2e-existing) action="use the supplied kubeconfig and preserve the cluster" ;;
  test-e2e-ci) action="use a prepared Kind cluster and leave cleanup to the caller" ;;
  setup-test-e2e) action="create a Kind cluster and record its identity" ;;
  verify-test-e2e) action="check the recorded Kind cluster identity" ;;
  cleanup-test-e2e) action="verify the recorded identity before cleanup" ;;
  -h|--help) echo "Usage: make {test-e2e|test-e2e-existing|test-e2e-ci} [E2E_DRY_RUN=true]"; exit 0 ;;
  *) echo "Unknown E2E target: ${target}" >&2; exit 2 ;;
esac
case "${E2E_DRY_RUN-false}" in
  true)
    printf 'Preview of %s: %s.\n' "${target}" "${action}"
    printf 'Filter: %s\nFocus: %s\nWorkers: %s\nTimeout: %s\n' \
      "${E2E_LABEL_FILTER:-<all>}" "${E2E_FOCUS:-<all>}" "${E2E_PARALLEL_NODES:-1}" "${E2E_TIMEOUT:-1h}"
    exit 0 ;;
  false) ;;
  *) echo "E2E_DRY_RUN must be true or false" >&2; exit 2 ;;
esac
exec python3 -B "$(dirname "$0")/run-e2e.py" "${target}"
