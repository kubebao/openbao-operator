#!/usr/bin/env bash
set -euo pipefail

if [[ "${OPENBAO_OPERATOR_SKIP_PRE_COMMIT:-}" == "1" ]]; then
	exit 0
fi

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

mapfile -t staged_files < <(git diff --cached --name-only --diff-filter=ACMR)

if [[ ${#staged_files[@]} -eq 0 ]]; then
	exit 0
fi

echo "[pre-commit] Checking staged diff for whitespace errors"
# Preserve upstream vendored files verbatim; verify-vendor checks their integrity.
git diff --cached --check -- . ':!vendor/**'

go_files=()
for path in "${staged_files[@]}"; do
	if [[ "$path" == vendor/* ]]; then
		continue
	fi
	if [[ "$path" == *.go ]]; then
		go_files+=("$path")
	fi
done

if [[ ${#go_files[@]} -eq 0 ]]; then
	exit 0
fi

if [[ ! -x "./bin/golangci-lint" ]]; then
	echo "[pre-commit] Missing ./bin/golangci-lint. Run 'make bootstrap' first." >&2
	exit 1
fi

echo "[pre-commit] Formatting staged Go files"
gofmt -w "${go_files[@]}"
git add "${go_files[@]}"

# Match verify-client and verify-cluster-cli. Each nested module resolves
# its own dependencies and linter configuration independently of the root.
mapfile -t dirs < <(for file in "${go_files[@]}"; do dirname "$file"; done | sort -u)
pkg_patterns=()
e2e_pkg_patterns=()
client_patterns=()
cli_patterns=()
for dir in "${dirs[@]}"; do
	case "$dir" in
	client | client/*) client_patterns+=(".${dir#client}") ;;
	cli | cli/*) cli_patterns+=(".${dir#cli}") ;;
	test/e2e | test/e2e/*) e2e_pkg_patterns+=("./$dir") ;;
	*) pkg_patterns+=("./$dir") ;;
	esac
done

lint_module() (
	local module=$1
	shift
	if (( $# == 0 )); then
		return 0
	fi
	echo "[pre-commit] Running golangci-lint in $module"
	cd "$module"
	GOWORK=off GOFLAGS=-mod=readonly "$repo_root/bin/golangci-lint" run "$@"
)

lint_module client "${client_patterns[@]}"
lint_module cli "${cli_patterns[@]}"

if [[ ${#pkg_patterns[@]} -gt 0 ]]; then
	echo "[pre-commit] Running golangci-lint on affected Go paths"
	"./bin/golangci-lint" run "${pkg_patterns[@]}"
fi

if [[ ${#e2e_pkg_patterns[@]} -gt 0 ]]; then
	echo "[pre-commit] Running golangci-lint on affected E2E Go paths"
	GOFLAGS="${GOFLAGS:-} -tags=e2e" "./bin/golangci-lint" run "${e2e_pkg_patterns[@]}"
fi
