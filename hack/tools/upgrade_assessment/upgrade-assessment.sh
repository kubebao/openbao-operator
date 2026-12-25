#!/usr/bin/env bash
# Assess an installation before an operator upgrade to 0.8. See
# website/content/docs/operate/upgrade-assessment.md.
set -euo pipefail
umask 077

usage() {
	cat >&2 <<'USAGE'
Usage:
  upgrade-assessment.sh collect --context CONTEXT --output FILE
      [--operator-namespace NAMESPACE] [--namespace NAMESPACE]...
  upgrade-assessment.sh assess FILE

collect reads the installation with "kubectl get" and creates FILE. It never requests Secrets or ConfigMaps.
assess reads only FILE. It exits with 2 if it finds a blocker and with 3 otherwise. It never exits with 0.
USAGE
	exit 1
}

fail() {
	echo "upgrade-assessment: $1" >&2
	exit 1
}

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
command -v jq >/dev/null || fail "jq is required"

# Print one word for the kubectl error text, which can contain names or credentials, and never the text itself.
# The last line holds the two exit codes.
classify() {
	awk '
		/\(Forbidden\)|\(Unauthorized\)|is forbidden|must be logged in/ { reason = "forbidden" }
		/have a resource type|could not find the requested resource/ { if (reason == "") reason = "not served" }
		{ last = $0 }
		END {
			split(last, code, " ")
			if (code[1] != "exit" || code[2] != "0") print (reason == "" ? "failed" : reason)
			else print (code[3] == "0" ? "ok" : "unreadable")
		}'
}

# Stream one list through the projection. Raw objects never reach a file, a variable, or the terminal.
read_list() {
	local read="$1" scope="$2" resource="$3" result
	shift 3
	result="$({
		{
			codes=(0 0)
			# jq loads the earlier records before it appends new ones.
			# shellcheck disable=SC2094
			kubectl --context "$context" --request-timeout=60s get "$resource" "$@" -o json 2>&4 |
				jq -cn --arg read "$read" --arg scope "$scope" --slurpfile seen "$part" -f "$dir/project.jq" \
					2>/dev/null >>"$part" || codes=("${PIPESTATUS[@]}")
			printf '\nexit %s %s\n' "${codes[0]}" "${codes[1]}" >&4
		} 4>&1 | classify
	})"
	jq -cn --arg read "$read" --arg scope "$scope" --arg result "$result" '{$read, $scope, $result}' >>"$part"
	[[ "$scope" != "*" ]] || scope="all namespaces"
	echo "$read ($scope): $result" >&2
}

collect() {
	local context="" output="" operator_namespace="openbao-operator-system" namespace
	local namespaces=()
	while [[ $# -gt 0 ]]; do
		[[ $# -ge 2 && -n "$2" ]] || usage
		case "$1" in
		--context) context="$2" ;;
		--output) output="$2" ;;
		--operator-namespace) operator_namespace="$2" ;;
		--namespace)
			[[ " ${namespaces[*]-} " != *" $2 "* ]] || fail "a namespace is repeated"
			namespaces+=("$2")
			;;
		*) usage ;;
		esac
		shift 2
	done
	[[ -n "$context" && -n "$output" ]] || usage
	for namespace in "$operator_namespace" ${namespaces[@]+"${namespaces[@]}"}; do
		[[ "$namespace" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || fail "invalid namespace name"
	done
	command -v kubectl >/dev/null || fail "kubectl is required"
	[[ ! -e "$output" && ! -L "$output" ]] || fail "the output file already exists"
	part="$(mktemp "$output.XXXXXX")" || fail "cannot create the output file"
	trap 'rm -f "$part"' EXIT

	jq -cn '{assessment: 2, started: (now | floor), namespaces: $ARGS.positional}' \
		--args ${namespaces[@]+"${namespaces[@]}"} >>"$part"

	read_list crds cluster customresourcedefinitions.apiextensions.k8s.io
	read_list policies cluster validatingadmissionpolicies.admissionregistration.k8s.io
	read_list bindings cluster validatingadmissionpolicybindings.admissionregistration.k8s.io
	read_list deployments operator deployments.apps -n "$operator_namespace"
	if [[ ${#namespaces[@]} -eq 0 ]]; then
		read_namespaced "*" --all-namespaces
	else
		for namespace in "${namespaces[@]}"; do
			read_namespaced "$namespace" -n "$namespace"
		done
	fi

	echo '{"complete":true}' >>"$part"
	# A link fails if the file appeared in the meantime.
	ln "$part" "$output" || fail "cannot create the output file"
}

# Clusters come first, because the projection compares ownership with their UIDs.
read_namespaced() {
	local scope="$1" managed="app.kubernetes.io/managed-by=openbao-operator"
	shift
	read_list clusters "$scope" openbaoclusters.kubebao.org "$@"
	read_list restores "$scope" openbaorestores.kubebao.org "$@"
	read_list tenants "$scope" openbaotenants.kubebao.org "$@"
	read_list statefulsets "$scope" statefulsets.apps "$@" -l "$managed"
	read_list claims "$scope" persistentvolumeclaims "$@" -l "$managed"
	read_list jobs "$scope" jobs.batch "$@" -l "$managed"
}

assess() {
	[[ $# -eq 1 && -f "$1" && -r "$1" ]] || usage
	local report
	report="$(jq -Rnr -f "$dir/assess.jq" <"$1" 2>/dev/null)" || fail "cannot assess the inventory"
	printf '%s\n' "$report"
	case "$report" in
	*"[blocker]"*) exit 2 ;;
	*) exit 3 ;;
	esac
}

[[ $# -gt 0 ]] || usage
command="$1"
shift
case "$command" in
collect) collect "$@" ;;
assess) assess "$@" ;;
*) usage ;;
esac
