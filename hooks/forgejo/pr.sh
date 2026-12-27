#!/bin/sh
# Example mill hook (on_publish / on_update / status) for Forgejo (and Gitea): the pull requests
# of a task's review branch on a self-hosted forge.
# POSIX sh; needs only git, curl and jq.
#
# Input: the mill/hook@1 JSON document on stdin (mill/forge-query@1 for the forge queries).
# Environment:
#   FORGEJO_TOKEN    access token with the repository scope: read:repository to read, and
#                    write:repository to open and update pull requests, and read:user for
#                    pr-comments, which asks GET /user who the token is (list it in hook_env);
#                    sent as "Authorization: token ..."
#   MILL_FORGEJO_API API base URL; by default derived from the remote URL: https://host/o/r(.git)
#                    gives https://host/api/v1 (a port is kept), git@host:o/r.git and
#                    ssh://git@host:222/o/r.git give https://host/api/v1. owner/repo always
#                    comes from the remote URL.
#   MILL_REMOTE      the remote read when the document names no remote_url (default origin)
#   MILL_FORGEJO_DRAFT when 0, new PRs are opened ready for review instead of as drafts
#   MILL_HOOK_EVENT  the event (publish, update, status, ready, stale); overrides the document's event
#   MILL_HOOK_CHECK  when 1, check the prerequisites and exit (mill doctor): curl, jq,
#                    FORGEJO_TOKEN, that GET /repos/{owner}/{repo} answers and that GET /user does (read:user); with
#                    MILL_HOOK_EVENT=status also whether the token can write commit statuses
#                    (a refusal only warns)
#   MILL_HOOK_EVENT also takes the events rerun, pr-state, pr-list and pr-comments.
#
# On publish/update it finds the open PR from review_branch (head.label, else head.ref) and updates
# its title and body, and its base when base_branch changed (a stacked PR retargeted); with none it
# opens one
# from review_branch into base_branch. Forgejo marks a draft by the title prefix "WIP: ": a new PR
# gets it unless MILL_FORGEJO_DRAFT=0, and an update keeps it while the PR still has it. A
# stacked task's body starts with "Stacked on #N: merge that first" (#N the open PR of
# parent_review_branch). On update, when the branch has no open PR and its newest PR was merged
# into repo_base_branch (or base_branch), it opens none and says so. It prints the PR's html_url.
# When merge_first is non-empty, the head commit (head_sha) also gets a mill/merge-order commit
# status: pending ("waits for #N") while the PR targets a dependency's review branch, success once
# it targets the base branch. A refused status (HTTP 403 or 404) only warns on stderr
# ("forgejo hook: warning: ..."): the PR is still published.
#
# On ready it finds the open PR from review_branch and, when its title starts with "WIP: ", PATCHes
# the title without that prefix, which marks the PR ready for review. A PR without the prefix is
# left alone (no PATCH). No open PR fails. It prints the PR's html_url.
# On stale it posts the mill/merge-order commit status failure ("stale base: wait for mill to
# re-publish") on head_sha. A refused status (HTTP 403 or 404) only warns on stderr.
#
# On status it reads the combined commit status of head_sha (GET .../commits/{sha}/status, every
# page) and prints one mill/status@1 object:
#   {"schema": "mill/status@1", "state": "success|failure|pending|none", "url": PR html_url,
#    "draft": title starts with "WIP: ", "mergeable": "mergeable|conflicting|unknown",
#    "checks": [{"name": context, "url": target_url, "state", "summary": description}]}
# A status failure or error is failure, pending is pending, any other state success. The
# statuses mill posts itself (context mill/...) are left out: a head with only those has state
# none. "url", "draft" and "mergeable" come from the open PR of review_branch and are left out
# when there is none; for a ready PR mergeable true is "mergeable", false "conflicting",
# anything else "unknown"; a draft (title starts with "WIP: ") is always "unknown".
# A document with "ci_probe": true names a CI probe branch that has no PR: the PR lookup is skipped and "url" is "".
# Forgejo's API serves no Actions job log, so a failing check
# has no "log" and the hook warns on stderr. A refused or failed statuses read exits non-zero.
#
# An unknown event, an API error or a missing prerequisite exits non-zero with a
# "forgejo hook: ..." message on stderr.
#
# On rerun it lists the Actions runs of head_sha (GET .../actions/runs?head_sha=...) and re-runs
# each through the Actions rerun endpoint (POST .../actions/runs/{run}/rerun). A server without
# that endpoint (HTTP 404 or 405, or no Actions API) fails with "forgejo hook: re-running CI is
# not supported by this server"; no run for head_sha is an error too. It prints nothing.
#
# On pr-state (a mill/forge-query@1 query with "branch") it prints the newest PR (highest number,
# any state) from that branch as one mill/pr-state@1 object: {"schema", "number", "state":
# "open|merged|closed|none", "target": base.ref, "url"}; merged when the PR is closed and merged
# (merged true or merged_at set), closed when closed unmerged, none with number 0 when no PR
# exists.
# On pr-list (a query with "branch_pattern", a shell case glob) it prints {"schema":
# "mill/pr-list@1", "prs": [{"number", "branch", "target", "url", "title"}]}: the open PRs whose
# head branch matches the pattern, read page by page.
#
# On pr-comments it lists the comments on PR "pr" of the query (else the open PR from "branch";
# with no PR it prints an empty list) as {"schema": "mill/pr-comments@1", "comments": [{"id",
# "author", "created_at", "url", "path", "line", "body", "confirmed"}]}, oldest first. Review
# (code) comments come from GET /pulls/{n}/reviews and each review's /comments: id review-<id>
# plus path and line (line, else position, original_line or original_position; left out when
# there is none). Conversation comments (GET /issues/{n}/comments) have id issue-<id> and no
# path or line. All pages are read.
# "Me" is the account of FORGEJO_TOKEN (GET /user, which needs the read:user scope). A "/mill fix" comment is one whose body,
# leading whitespace removed, starts with "/mill fix" followed by whitespace or its end. A
# comment is confirmed when:
#   - review comment: a later /mill fix review comment of mine on the same path and line (its
#     thread), or one whose in_reply_to_id names it, exists;
#   - conversation comment: a later (greater created_at) conversation comment of mine is a
#     /mill fix comment and either links the comment's html_url (as a URL token), or quotes its
#     whole body (its ">" lines, markers removed), or its first line is exactly "/mill fix <id>"
#     or "/mill fix issue-<id>" with the comment's numeric id.
# My own comments are listed like any other, except marker-only ones: those whose lines, blank
# and quoted (">") lines left out, are a single "/mill fix" line with at most one word after it.
# (Forgejo reactions are not read: a +1 does not confirm.)

# The request helpers (urlencode) are there for the event handlers; until every one of them is
# used, shellcheck would call them unreachable (SC2317) or never invoked (SC2329).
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

# fetch_statuses SHA FILE: writes the statuses of the combined commit status of SHA to FILE as one
# JSON array. The combined status is paginated (limit=50): pages are read until total_count
# statuses are collected or a page comes back without statuses.
fetch_statuses() {
	: >"$tmp/status-items"
	status_page=1
	status_seen=0
	while :; do
		page_body=$(api_call GET "/repos/$repo/commits/$1/status?limit=50&page=$status_page")
		printf '%s' "$page_body" | jq -c 'if type != "object" then error("not a combined status") else (.statuses // [])[] end' \
			>>"$tmp/status-items" || die "unexpected response reading the combined status of $1: want a JSON object"
		page_count=$(printf '%s' "$page_body" | jq '(.statuses // []) | length') ||
			die "unexpected response reading the combined status of $1"
		total=$(printf '%s' "$page_body" | jq '.total_count // 0') ||
			die "unexpected response reading the combined status of $1"
		status_seen=$((status_seen + page_count))
		if [ "$page_count" -eq 0 ] || [ "$status_seen" -ge "$total" ]; then
			break
		fi
		status_page=$((status_page + 1))
	done
	jq -s '.' "$tmp/status-items" >"$2" || die "cannot collect the statuses of $1"
}

need_token() {
	[ -n "${FORGEJO_TOKEN:-}" ] || die "set FORGEJO_TOKEN (a Forgejo access token with the repository and read:user scopes) and list it in hook_env"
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
	# pr-comments asks GET /user who the token is, which needs the read:user scope.
	api_request GET "/user"
	case $status in
	2??) ;;
	401 | 403) die "the token cannot read its own account (GET $url: HTTP $status: $(api_message)): give it the read:user scope, which pr-comments needs" ;;
	*) die "GET $url failed: HTTP $status: $(api_message): check the token and MILL_FORGEJO_API" ;;
	esac
	# With the status event configured the hook also posts mill/merge-order commit statuses: a
	# status on the all-zero SHA, which no repository holds, is answered 422 (or 400) only when
	# the token may write statuses, so nothing is ever created. A refusal only warns.
	statuses_ok=""
	if [ "${MILL_HOOK_EVENT:-}" = status ]; then
		api_request POST "/repos/$repo/statuses/0000000000000000000000000000000000000000" \
			'{"state":"pending","context":"mill/permission-probe"}'
		case $status in
		2?? | 400 | 422) statuses_ok="; token may write commit statuses" ;;
		403 | 404)
			echo "forgejo hook: warning: the token cannot write commit statuses (HTTP $status): give it the write:repository scope on $repo; stacked PRs will get no mill/merge-order status" >&2
			;;
		*)
			echo "forgejo hook: warning: could not confirm the token can write commit statuses (HTTP $status): check the token and MILL_FORGEJO_API; it needs the write:repository scope on $repo for the mill/merge-order status of stacked PRs" >&2
			;;
		esac
	fi
	echo "forgejo hook: ok ($repo at $api$statuses_ok)"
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
publish | update | status | ready | stale) ;;
"") die "no event: the document names none and MILL_HOOK_EVENT is unset" ;;
rerun | pr-state | pr-list | pr-comments) ;;
*) die "unknown event \"$event\": this hook does not handle it (check the document's event and MILL_HOOK_EVENT)" ;;
esac

# The forge queries and rerun need no review branch: they are answered first.
# A PR is matched on its head.label, falling back to head.ref when the label is missing or empty:
# Forgejo rewrites head.ref once the branch is deleted, while head.label keeps the branch name.
# hb is the branch of a PR; every jq program that matches PRs by branch starts with $hb_def.
# shellcheck disable=SC2016 # a jq program, not a shell expansion
hb_def='def hb: (.head.label // "") as $l | if $l != "" then $l else .head.ref end;'

if [ "$event" = pr-state ]; then
	query_branch=$(field branch)
	[ -n "$query_branch" ] || die "branch missing from the pr-state query"
	resolve_repo
	api_list "/repos/$repo/pulls?state=all" "$tmp/all"
	# The newest PR (highest number) of the branch decides; an unknown state is an error.
	jq --arg b "$query_branch" "$hb_def"'
		map(select(hb == $b)) | max_by(.number) as $pr
		| {schema: "mill/pr-state@1"}
		+ if $pr == null then {number: 0, state: "none", target: "", url: ""}
		  else {number: $pr.number,
			state: (if $pr.state == "open" then "open"
				elif $pr.state == "closed" then (if $pr.merged == true or $pr.merged_at != null then "merged" else "closed" end)
				else error("unknown pull request state \($pr.state)") end),
			target: ($pr.base.ref // ""), url: ($pr.html_url // "")} end' "$tmp/all" ||
		die "unexpected response listing the pull requests of $query_branch"
	exit 0
fi

if [ "$event" = pr-list ]; then
	pattern=$(field branch_pattern)
	[ -n "$pattern" ] || die "branch_pattern missing from the pr-list query"
	resolve_repo
	api_list "/repos/$repo/pulls?state=open" "$tmp/open"
	# One line per open PR: its head branch, a tab, its mill/pr-list@1 entry (git refuses control
	# characters in branch names, and tojson escapes them).
	jq -r "$hb_def"'.[] | select(.state == "open")
		| hb + "\t" + ({number, branch: hb, target: (.base.ref // ""),
			url: (.html_url // ""), title: (.title // "")} | tojson)' "$tmp/open" >"$tmp/page" ||
		die "unexpected response listing the open pull requests of $repo"
	tab=$(printf '\t')
	: >"$tmp/prs"
	while IFS=$tab read -r ref entry; do
		# The pattern is a shell glob on purpose.
		# shellcheck disable=SC2254
		case $ref in
		$pattern) printf '%s\n' "$entry" >>"$tmp/prs" ;;
		esac
	done <"$tmp/page"
	jq -s '{schema: "mill/pr-list@1", prs: .}' "$tmp/prs" || die "cannot build the mill/pr-list@1 answer"
	exit 0
fi

if [ "$event" = pr-comments ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the pr-comments query"
	resolve_repo
	number=$(field pr)
	if [ -z "$number" ] || [ "$number" = 0 ]; then
		query_branch=$(field branch)
		[ -n "$query_branch" ] || die "pr and branch missing from the pr-comments query: give one of them"
		# The open PR from the branch, matched on head.label (else head.ref) over every open PR (as find_pr below).
		api_list "/repos/$repo/pulls?state=open" "$tmp/open"
		pr=$(jq -c --arg b "$query_branch" "$hb_def"'map(select(hb == $b)) | max_by(.number) // empty' "$tmp/open") ||
			die "unexpected response listing the open pull requests of $query_branch"
		if [ -z "$pr" ]; then
			jq -n '{schema: "mill/pr-comments@1", comments: []}'
			exit 0
		fi
		number=$(printf '%s' "$pr" | jq -r '.number') || die "unexpected response reading the pull request of $query_branch"
	fi
	case $number in
	*[!0-9]*) die "pr in the pr-comments query is not a pull request number: $number" ;;
	esac
	user=$(api_call GET /user)
	me=$(printf '%s' "$user" | jq -r '.login // empty') || die "unexpected response reading the authenticated user"
	[ -n "$me" ] || die "GET /user did not name the authenticated user: check FORGEJO_TOKEN"
	api_list "/repos/$repo/issues/$number/comments" "$tmp/issue.json"
	api_list "/repos/$repo/pulls/$number/reviews" "$tmp/reviews.json"
	jq -r '.[] | .id' "$tmp/reviews.json" >"$tmp/review-ids" ||
		die "unexpected reviews on pull request #$number"
	: >"$tmp/review-items"
	while read -r review_id; do
		api_list "/repos/$repo/pulls/$number/reviews/$review_id/comments" "$tmp/review-part.json"
		jq -c '.[]' "$tmp/review-part.json" >>"$tmp/review-items" ||
			die "unexpected comments on review $review_id of pull request #$number"
	done <"$tmp/review-ids"
	jq -s '.' "$tmp/review-items" >"$tmp/review.json" || die "cannot collect the review comments of pull request #$number"
	jq -n --arg me "$me" --slurpfile review "$tmp/review.json" --slurpfile issue "$tmp/issue.json" '
		def norm: gsub("\r\n"; "\n") | gsub("^\\s+|\\s+$"; "");
		def is_fix: (.body // "") | norm | test("^/mill fix(\\s|$)");
		def mine: (.user.login // "") == $me;
		# marker_only: apart from blank and quoted lines, one "/mill fix" line with at most one word.
		def marker_only: [(.body // "") | norm | split("\n")[] | select(test("^\\s*(>|$)") | not)]
			| length == 1 and (.[0] | test("^\\s*/mill fix(\\s+\\S+)?\\s*$"));
		def quoted: [(.body // "") | norm | split("\n")[] | select(startswith(">"))
			| ltrimstr(">") | ltrimstr(" ")] | join("\n") | norm;
		def urls: [(.body // "") | scan("https?://[^\\s()<>\\[\\]\"'\''`]+")];
		# line: the line of a review comment (position, else the original one; 0 is none).
		def line: [.line, .position, .original_line, .original_position | select(. != null and . != 0)][0];
		$review[0] as $review | $issue[0] as $issue
		| [$review[] | select(mine and is_fix)] as $rfixes
		| [$issue[] | select(mine and is_fix)] as $fixes
		| ([$review[] | select((mine and marker_only) | not)
			| . as $c
			| {id: "review-\(.id)", author: (.user.login // ""), created_at: (.created_at // ""),
			   url: (.html_url // "")}
			+ (if (($c.path // "") != "") then {path: $c.path} else {} end)
			+ ($c | line | if . != null then {line: .} else {} end)
			+ {body: ($c.body // ""),
			   confirmed: any($rfixes[]; .created_at > $c.created_at
				and ((.id != $c.id) and (.path // "") == ($c.path // "") and (line == ($c | line)))
				or (.in_reply_to_id // null) == $c.id)}]
		 + [$issue[] | select((mine and marker_only) | not)
			| . as $c
			| ($c.body // "" | norm) as $cbody
			| {id: "issue-\(.id)", author: (.user.login // ""), created_at: (.created_at // ""),
			   url: (.html_url // ""), body: ($c.body // ""),
			   confirmed: any($fixes[]; .created_at > $c.created_at
					and (((($c.html_url // "") != "") and any(urls[]; . == $c.html_url))
						or (quoted as $q | $q != "" and $q == $cbody)
						or (((.body // "") | norm | split("\n")[0])
							| test("^/mill fix\\s+(issue-)?\($c.id)\\s*$"))))}])
		| sort_by(.created_at)
		| {schema: "mill/pr-comments@1", comments: .}' ||
		die "unexpected comments on pull request #$number"
	exit 0
fi

if [ "$event" = rerun ]; then
	head_sha=$(field head_sha)
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	resolve_repo
	unsupported="re-running CI is not supported by this server"
	api_request GET "/repos/$repo/actions/runs?head_sha=$head_sha&limit=50"
	case $status in
	2??) ;;
	404 | 405) die "$unsupported" ;;
	*) die "GET $url failed: HTTP $status: $(api_message)" ;;
	esac
	jq -r --arg sha "$head_sha" '(.workflow_runs // [])[]
		| select((.head_sha // $sha) == $sha) | .id' "$out" >"$tmp/runs" ||
		die "unexpected response listing the Actions runs of $head_sha"
	[ -s "$tmp/runs" ] ||
		die "no Actions run for $head_sha in $repo: nothing to re-run; wait for CI to start or check its runs on the forge"
	while read -r run_id; do
		api_request POST "/repos/$repo/actions/runs/$run_id/rerun"
		case $status in
		2??) ;;
		404 | 405) die "$unsupported" ;;
		*) die "re-running Actions run $run_id failed: POST $url: HTTP $status: $(api_message)" ;;
		esac
	done <"$tmp/runs"
	exit 0
fi

branch=$(field review_branch)
# Forgejo marks a draft by a title prefix: the PR is a draft while its title starts with it.
wip="WIP: "

# find_pr BRANCH: prints the open PR from BRANCH as one JSON object, or nothing. Forgejo's list
# has no head filter that works across versions, so every open PR is read and matched on head.label (else head.ref).
find_pr() {
	api_list "/repos/$repo/pulls?state=open" "$tmp/open"
	jq -c --arg b "$1" "$hb_def"'map(select(hb == $b)) | max_by(.number) // empty' "$tmp/open" ||
		die "unexpected response listing the open pull requests of $1"
}

if [ "$event" = status ]; then
	head_sha=$(field head_sha)
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	resolve_repo
	fetch_statuses "$head_sha" "$tmp/statuses"
	# A CI probe branch has no PR: report its head's state and print url "".
	ci_probe=$(field ci_probe)
	pr=""
	if [ "$ci_probe" != true ] && [ -n "$branch" ]; then
		pr=$(find_pr "$branch")
	fi
	[ -n "$pr" ] || pr=null
	jq --argjson pr "$pr" --arg probe "$ci_probe" '
		# cut: s cut to at most n bytes of UTF-8, on a character boundary.
		def cut($n):
			reduce explode[] as $c ({len: 0, out: [], full: false};
				if .full then .
				else ($c | if . < 128 then 1 elif . < 2048 then 2 elif . < 65536 then 3 else 4 end) as $w
					| if .len + $w > $n then .full = true else .len += $w | .out += [$c] end
				end)
			| .out | implode;
		def status_state:
			if . == "failure" or . == "error" then "failure"
			elif . == "pending" then "pending"
			else "success" end;
		# The statuses mill posts itself are not CI: they never count as checks.
		[.[]
			| select((.context // "") | startswith("mill/") | not)
			| {name: .context, url: (.target_url // ""), state: ((.status // .state // "") | status_state)}
			+ (if (.description // "") != "" then {summary: (.description | cut(2048))} else {} end)] as $checks
		| {
			schema: "mill/status@1",
			state: (if any($checks[]; .state == "failure") then "failure"
				elif any($checks[]; .state == "pending") then "pending"
				elif ($checks | length) > 0 then "success"
				else "none" end),
			checks: $checks
		}
		+ (if $pr != null then {url: ($pr.html_url // "")} elif $probe == "true" then {url: ""} else {} end)
		+ (if $pr != null then
			(($pr.title // "") | startswith("WIP: ")) as $draft
			| {draft: $draft,
			 mergeable: (if $draft then "unknown"
				elif $pr.mergeable == true then "mergeable"
				elif $pr.mergeable == false then "conflicting"
				else "unknown" end)}
		  else {} end)' "$tmp/statuses" >"$tmp/status.json" ||
		die "unexpected response reading the commit statuses of $head_sha"
	# Forgejo's API serves no Actions job log, so a failing check is reported without its log
	# lines: only its name, URL and description.
	jq -r '.checks[] | select(.state == "failure") | .name' "$tmp/status.json" >"$tmp/failing" ||
		die "cannot list the failing checks of $head_sha"
	while IFS= read -r check; do
		echo "forgejo hook: warning: the Forgejo API serves no job log for check $check; it is reported without its log lines" >&2
	done <"$tmp/failing"
	cat "$tmp/status.json" || die "cannot print the status document"
	exit 0
fi

if [ "$event" = ready ]; then
	[ -n "$branch" ] || die "review_branch missing from the hook input"
	resolve_repo
	pr=$(find_pr "$branch")
	[ -n "$pr" ] || die "no open pull request from $branch to mark ready for review: publish the task first"
	number=$(printf '%s' "$pr" | jq -r '.number') || die "unexpected response reading the pull request of $branch"
	old_title=$(printf '%s' "$pr" | jq -r '.title // ""') || die "unexpected response reading pull request #$number"
	resp=$pr
	# A PR without the WIP prefix is already ready: it is left alone.
	case $old_title in
	"$wip"*)
		payload=$(jq -n --arg title "${old_title#"$wip"}" '{title: $title}') ||
			die "cannot build the update of pull request #$number"
		resp=$(api_call PATCH "/repos/$repo/pulls/$number" "$payload")
		;;
	esac
	printf '%s' "$resp" | jq -r '.html_url // empty' || die "unexpected response reading pull request #$number"
	exit 0
fi

if [ "$event" = stale ]; then
	head_sha=$(field head_sha)
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	resolve_repo
	# mill/merge-order fails until the update that re-publishes the task sets it back to success.
	api_request POST "/repos/$repo/statuses/$head_sha" \
		'{"state":"failure","context":"mill/merge-order","description":"stale base: wait for mill to re-publish"}'
	case $status in
	2??) ;;
	403 | 404)
		echo "forgejo hook: warning: could not set the mill/merge-order status on $head_sha (HTTP $status: $(api_message)): give the token the write:repository scope on $repo" >&2
		;;
	*) die "POST $url failed: HTTP $status: $(api_message)" ;;
	esac
	exit 0
fi

base=$(field base_branch)
title=$(field title)
description=$(field description)
parent_branch=$(field parent_review_branch)
head_sha=$(field head_sha)

[ -n "$branch" ] || die "review_branch missing from the hook input"
[ -n "$base" ] || die "base_branch missing from the hook input"
resolve_repo

# merge_first: the task's published or landed dependencies, one JSON object per line, each
# with "label" (#N, or the review branch when the PR number is unknown).
merge_first=$(printf '%s' "$input" | jq -c '(.merge_first // [])[]
	| {label: (if (.pr_number // 0) > 0 then "#\(.pr_number)" else .review_branch end),
	   task_id: (.task_id // ""), review_branch: (.review_branch // ""), landed: (.landed == true)}') ||
	die "merge_first in the hook input is not a list of objects"

body=$description
if [ -n "$parent_branch" ]; then
	parent=$(find_pr "$parent_branch")
	if [ -n "$parent" ]; then
		parent_number=$(printf '%s' "$parent" | jq -r '.number') ||
			die "unexpected response reading the pull request of $parent_branch"
		stacked="Stacked on #$parent_number: merge that first"
	else
		stacked="Stacked on $parent_branch"
	fi
	body=$(printf '%s\n\n%s' "$stacked" "$description")
fi

# Forgejo marks a draft by a title prefix: new PRs are drafts unless MILL_FORGEJO_DRAFT=0.
draft=true
if [ "${MILL_FORGEJO_DRAFT:-}" = 0 ]; then
	draft=false
fi

pr=$(find_pr "$branch")
if [ -z "$pr" ] && [ "$event" = update ]; then
	# The PR may have been merged while mill re-published the branch: never open a second one.
	repo_base=$(field repo_base_branch)
	[ -n "$repo_base" ] || repo_base=$base
	api_list "/repos/$repo/pulls?state=all" "$tmp/all"
	merged=$(jq -r --arg b "$branch" --arg base "$repo_base" "$hb_def"'
		map(select(hb == $b)) | max_by(.number)
		| select(. != null and (.merged == true or .merged_at != null) and .base.ref == $base)
		| .number' "$tmp/all") ||
		die "unexpected response listing the pull requests of $branch"
	if [ -n "$merged" ]; then
		echo "pull request #$merged of $branch was already merged into $repo_base; no new pull request opened"
		exit 0
	fi
fi

if [ -n "$pr" ]; then
	number=$(printf '%s' "$pr" | jq -r '.number') || die "unexpected response reading the pull request of $branch"
	old_title=$(printf '%s' "$pr" | jq -r '.title // ""') || die "unexpected response reading pull request #$number"
	old_base=$(printf '%s' "$pr" | jq -r '.base.ref // ""') || die "unexpected response reading pull request #$number"
	# A PR that is still a draft keeps its WIP prefix; one the operator marked ready stays ready.
	case $old_title in
	"$wip"*) title="$wip$title" ;;
	esac
	# base only when it changed: a stacked PR is retargeted once its parent landed.
	payload=$(jq -n --arg title "$title" --arg body "$body" --arg base "$base" --arg old_base "$old_base" \
		'{title: $title, body: $body} + (if $base != $old_base then {base: $base} else {} end)') ||
		die "cannot build the update of pull request #$number"
	resp=$(api_call PATCH "/repos/$repo/pulls/$number" "$payload")
else
	if [ "$draft" = true ]; then
		title="$wip$title"
	fi
	payload=$(jq -n --arg head "$branch" --arg base "$base" --arg title "$title" --arg body "$body" \
		'{head: $head, base: $base, title: $title, body: $body}') ||
		die "cannot build the new pull request of $branch"
	resp=$(api_call POST "/repos/$repo/pulls" "$payload")
fi
if [ -n "$merge_first" ]; then
	# mill/merge-order: pending while the PR targets a dependency's review branch, success once
	# it targets the base branch.
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	payload=$(printf '%s\n' "$merge_first" | jq -s --arg base "$base" --arg parent "$parent_branch" '
		(map(select(.landed | not))) as $waiting
		| if $base == $parent or any(.[]; .review_branch == $base) then
			{state: "pending",
			 description: ("waits for " + (if ($waiting | length) > 0 then ($waiting | map(.label) | join(", ")) else $base end))}
		  else {state: "success", description: "targets the base branch"} end
		| . + {context: "mill/merge-order"}') || die "cannot build the mill/merge-order status"
	# A refused status only warns: the PR itself is published.
	api_request POST "/repos/$repo/statuses/$head_sha" "$payload"
	case $status in
	2??) ;;
	403 | 404)
		echo "forgejo hook: warning: could not set the mill/merge-order status on $head_sha (HTTP $status: $(api_message)): give the token the write:repository scope on $repo" >&2
		;;
	*) die "POST $url failed: HTTP $status: $(api_message)" ;;
	esac
fi
printf '%s' "$resp" | jq -r '.html_url // empty' || die "unexpected response publishing the pull request of $branch"
