#!/usr/bin/env bash
set -euo pipefail

if [[ "${OPENBAO_OPERATOR_SKIP_PRE_COMMIT:-}" == "1" ]]; then
	exit 0
fi

cd "$(git rev-parse --show-toplevel)"

echo "[pre-commit] Checking staged diff for whitespace errors"
# Preserve upstream vendored files verbatim; verify-vendor checks their integrity.
git diff --cached --check -- . ':!vendor/**'

# macOS ships bash 3.2, which has no mapfile.
go_files=()
while IFS= read -r path; do
	go_files+=("$path")
done < <(git diff --cached --name-only --diff-filter=ACMR -- '*.go' ':!vendor/**')

if [[ ${#go_files[@]} -eq 0 ]]; then
	exit 0
fi

if [[ ! -x ./bin/golangci-lint ]]; then
	echo "[pre-commit] Installing golangci-lint"
	make golangci-lint
fi

echo "[pre-commit] Formatting staged Go files"
gofmt -w "${go_files[@]}"
git add "${go_files[@]}"

pkg_patterns=()
e2e_pkg_patterns=()
while IFS= read -r dir; do
	case "$dir" in
	test/e2e | test/e2e/*) e2e_pkg_patterns+=("./$dir") ;;
	*) pkg_patterns+=("./$dir") ;;
	esac
done < <(for file in "${go_files[@]}"; do dirname "$file"; done | sort -u)

if [[ ${#pkg_patterns[@]} -gt 0 ]]; then
	echo "[pre-commit] Running golangci-lint on affected Go paths"
	./bin/golangci-lint run "${pkg_patterns[@]}"
fi

if [[ ${#e2e_pkg_patterns[@]} -gt 0 ]]; then
	echo "[pre-commit] Running golangci-lint on affected E2E Go paths"
	GOFLAGS="${GOFLAGS:-} -tags=e2e" ./bin/golangci-lint run "${e2e_pkg_patterns[@]}"
fi
