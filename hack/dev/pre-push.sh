#!/usr/bin/env bash
set -euo pipefail

if [[ "${OPENBAO_OPERATOR_SKIP_PRE_PUSH:-}" == "1" ]]; then
	exit 0
fi

cd "$(git rev-parse --show-toplevel)"

echo "[pre-push] Running make lint-ci"
make -j4 lint-ci
