#!/bin/sh
# Example mill hook (on_publish / on_update / status) for Forgejo (and Gitea): the pull requests
# of a task's review branch on a self-hosted forge.
# POSIX sh; needs only git, curl and jq.
#
# Input: the mill/hook@1 JSON document on stdin (mill/forge-query@1 for the forge queries).
# Environment:
#   FORGEJO_TOKEN    access token with the repository scope: read:repository to read, and
#                    write:repository to open and update pull requests (list it in hook_env);
#                    sent as "Authorization: token ..."
#   MILL_FORGEJO_API API base URL; by default derived from the remote URL: https://host/o/r(.git)
#                    gives https://host/api/v1 (a port is kept), git@host:o/r.git and
#                    ssh://git@host:222/o/r.git give https://host/api/v1. owner/repo always
#                    comes from the remote URL.
#   MILL_REMOTE      the remote read when the document names no remote_url (default origin)
#   MILL_HOOK_EVENT  the event; overrides the document's event
#   MILL_HOOK_CHECK  when 1, check the prerequisites and exit (mill doctor): curl, jq,
#                    FORGEJO_TOKEN and that GET /repos/{owner}/{repo} answers
#
# An unknown event, an API error or a missing prerequisite exits non-zero with a
# "forgejo hook: ..." message on stderr.

# The request helpers (api_call, api_list, urlencode) are there for the event handlers; until
# every one of them is used, shellcheck would call them unreachable (SC2317) or never invoked (SC2329).
# shellcheck disable=SC2317,SC2329

set -eu

die() {
	echo "forgejo hook: $*" >&2
	exit 1
}

if [ "${MILL_HOOK_CHECK:-}" = 1 ]; then
	command -v git >/dev/null 2>&1 || die "git not found: install git"
	command -v curl >/dev/null 2>&1 || die "curl not found: install curl"
	command -v jq >/dev/null 2>&1 || die "jq not found: install jq"
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/mill-fj-hook.XXXXXX") || die "cannot create a temporary directory"
trap 'rm -rf "$tmp"' EXIT

# forge_from_url URL: sets derived_api to the API base URL of the forge hosting the remote URL
# and repo to its owner/repo; fails for a URL of another form.
forge_from_url() {
	rest=$1
	case $rest in
	https://* | http://*)
		scheme=${rest%%://*}
		rest=${rest#*://}
		host=${rest%%/*}
		path=${rest#"$host"}
		path=${path#/}
		# User info goes; a port stays: it is the web (and API) port.
		host=${host##*@}
		;;
	ssh://*)
		scheme=https
		rest=${rest#ssh://}
		host=${rest%%/*}
		path=${rest#"$host"}
		path=${path#/}
		# User info and the SSH port go: the API is served over HTTPS on its default port.
		host=${host##*@}
		host=${host%%:*}
		;;
	*://*) return 1 ;;
	*@*:*)
		scheme=https
		host=${rest%%:*}
		path=${rest#*:}
		host=${host##*@}
		;;
	*) return 1 ;;
	esac
	case $host in
	"" | */* | *:) return 1 ;;
	esac
	path=${path%/}
	path=${path%.git}
	case $path in
	*/*/* | /* | */ | "") return 1 ;;
	*/*) ;;
	*) return 1 ;;
	esac
	derived_api="$scheme://$host/api/v1"
	repo=$path
}

# resolve_repo: sets repo (owner/repo) from remote_url, else from the remote MILL_REMOTE
# (default origin), and api to MILL_FORGEJO_API, else to the base derived from that URL.
resolve_repo() {
	if [ -z "$remote_url" ]; then
		remote_url=$(git remote get-url "${MILL_REMOTE:-origin}" 2>/dev/null) ||
			die "cannot read the URL of remote ${MILL_REMOTE:-origin}: run inside the repository or set MILL_REMOTE"
	fi
	forge_from_url "$remote_url" ||
		die "cannot parse the host and owner/repo from remote URL $remote_url: want https://host/owner/repo, git@host:owner/repo or ssh://git@host[:port]/owner/repo"
	api=${MILL_FORGEJO_API:-$derived_api}
	api=${api%/}
}

# config_quote VALUE: prints VALUE with \ and " escaped for a double-quoted curl config value.
# printf is a shell builtin, so VALUE never appears in another process's arguments.
config_quote() {
	printf '%s' "$1" | sed 's/[\\"]/\\&/g'
}

# api_message: prints Forgejo's message from the response in $out, else the response itself.
api_message() {
	msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
	[ -n "$msg" ] || msg=$(cat "$out")
	printf '%s' "$msg"
}

# api_call METHOD PATH [JSON-BODY]: prints the response body; fails on any HTTP error with the
# status and Forgejo's message.
api_call() {
	api_request "$@"
	case $status in
	2??) cat "$out" ;;
	*) die "$method $url failed: HTTP $status: $(api_message)" ;;
	esac
}

# api_request METHOD PATH [JSON-BODY]: sends the request and sets status to the HTTP status code,
# leaving the response body in $out; fails only when curl cannot reach the API. The token reaches
# curl as a config on stdin (-K -), never on its command line, so other users cannot read it from
# the process list; the request body goes through a file because stdin carries that config.
api_request() {
	method=$1
	url="$api$2"
	out="$tmp/response"
	has_body=0
	if [ $# -ge 3 ]; then
		printf '%s' "$3" >"$tmp/request"
		has_body=1
	fi
	set -- -sS -o "$out" -w '%{http_code}' -X "$method" -H "Accept: application/json"
	if [ "$has_body" = 1 ]; then
		set -- "$@" -H "Content-Type: application/json" --data-binary "@$tmp/request"
	fi
	token=$(config_quote "$FORGEJO_TOKEN") || die "cannot build the curl auth config"
	status=$(curl -K - "$@" "$url" <<EOF
header = "Authorization: token $token"
EOF
) || die "$method $url failed: curl could not reach the API (check MILL_FORGEJO_API, the remote URL and the network)"
}

urlencode() {
	jq -rn --arg v "$1" '$v | @uri'
}

# api_list PATH FILE: writes every item of the paginated list at PATH to FILE as one JSON array.
# It reads page after page (limit=50, Forgejo's default maximum) until a page comes back empty,
# so a server with a lower maximum is read in full too.
api_list() {
	case $1 in
	*\?*) list_sep='&' ;;
	*) list_sep='?' ;;
	esac
	: >"$tmp/items"
	list_page=1
	while :; do
		page_body=$(api_call GET "$1${list_sep}limit=50&page=$list_page")
		printf '%s' "$page_body" | jq -c 'if type != "array" then error("not a list") else .[] end' >>"$tmp/items" ||
			die "unexpected response reading $1: want a JSON list"
		list_count=$(printf '%s' "$page_body" | jq 'length') || die "unexpected response reading $1"
		[ "$list_count" -gt 0 ] || break
		list_page=$((list_page + 1))
	done
	jq -s '.' "$tmp/items" >"$2" || die "cannot collect the list $1"
}

need_token() {
	[ -n "${FORGEJO_TOKEN:-}" ] || die "set FORGEJO_TOKEN (a Forgejo access token with the repository scope) and list it in hook_env"
}

if [ "${MILL_HOOK_CHECK:-}" = 1 ]; then
	need_token
	input=""
	if [ ! -t 0 ]; then
		input=$(cat)
	fi
	remote_url=""
	if [ -n "$input" ]; then
		remote_url=$(printf '%s' "$input" | jq -r '.remote_url // empty') ||
			die "stdin is not valid JSON"
	fi
	resolve_repo
	api_request GET "/repos/$repo"
	case $status in
	2??) ;;
	401) die "GET $url refused the token (HTTP 401: $(api_message)): set FORGEJO_TOKEN to a valid Forgejo access token" ;;
	403 | 404) die "the token cannot read $repo (HTTP $status: $(api_message)): give it the read:repository scope (write:repository to open pull requests) and access to $repo" ;;
	*) die "GET $url failed: HTTP $status: $(api_message): check MILL_FORGEJO_API and the remote URL" ;;
	esac
	name=$(jq -r '.full_name // empty' "$out") || die "unexpected response reading $repo: want a JSON repository"
	[ -n "$name" ] || die "GET $url did not name the repository: check MILL_FORGEJO_API ($api)"
	echo "forgejo hook: ok ($repo at $api)"
	exit 0
fi

need_token
input=$(cat)
field() {
	printf '%s' "$input" | jq -r --arg k "$1" '.[$k] // empty' || die "stdin is not valid mill/hook@1 JSON"
}
remote_url=$(field remote_url)
event=${MILL_HOOK_EVENT:-$(field event)}

case $event in
"") die "no event: the document names none and MILL_HOOK_EVENT is unset" ;;
*) die "unknown event \"$event\": this hook does not handle it (check the document's event and MILL_HOOK_EVENT)" ;;
esac
