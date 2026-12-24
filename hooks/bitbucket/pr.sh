#!/bin/sh
# Example mill hook (on_publish / on_update / status): opens or updates the Bitbucket Cloud pull
# request for a task's review branch, reports the build statuses of its head commit, marks the PR
# ready for review, flags its stale base, re-runs its CI, or answers the forge queries pr-state,
# pr-list and pr-comments. POSIX sh; needs only git, curl and jq.
#
# Input: the mill/hook@1 JSON document on stdin (mill/forge-query@1 for pr-state, pr-list and
# pr-comments).
# Environment:
#   BITBUCKET_TOKEN     API or repository access token with pull request read/write (for
#                       status repository and pipelines read; for tasks with dependencies
#                       repository write, to post build statuses; for rerun pipelines
#                       write), sent as a Bearer token
#                       (list it in hook_env); without repository write or without pull
#                       request write for tasks the hook still publishes and only warns
#   BITBUCKET_USER      when set, BITBUCKET_USER:BITBUCKET_TOKEN is sent as basic auth instead
#                       (Atlassian account email or username with an API token / app password)
#   MILL_BITBUCKET_API  API base URL (default https://api.bitbucket.org/2.0; tests)
#   MILL_BITBUCKET_DRAFT when 0, new PRs are created ready for review instead of as drafts
#   MILL_HOOK_EVENT     the event (publish, update, status, ready, stale, rerun, pr-state,
#                       pr-list, pr-comments); overrides the document's event
#   MILL_HOOK_CHECK     when 1, check the prerequisites and exit (mill doctor); it also probes
#                       build status write by posting {} to the main branch's statuses/build,
#                       which Bitbucket rejects with 400 when allowed, so it creates nothing; a
#                       refusal or any other answer only warns on stderr
#
# On publish/update it prints the PR's links.html.href. When merge_first is non-empty, the PR gets
# one task "Merge #N (<task_id>) first" per dependency that has not landed (an update creates the
# missing ones and resolves those of landed dependencies), and head_sha gets the build status
# mill/merge-order: INPROGRESS ("waits for #N") while the PR targets a dependency's review branch,
# SUCCESSFUL once it targets the base branch. When Bitbucket refuses that status (the token lacks
# Repositories: Write) or a task call (the token lacks Pull requests: Write), the hook prints a
# "bitbucket hook: warning: ..." line on stderr, still prints the PR's links.html.href and exits 0;
# when listing the existing tasks is refused, it skips resolving and creating tasks. Failing to
# reach the API stays fatal. The draft flag is only ever set on create.
# On update, when the branch has no open PR and its newest PR was merged into the repository's
# base branch (repo_base_branch, else base_branch), the hook opens no PR, sets no status, prints
# one line saying so (without a URL) and exits 0.
# On status it prints one mill/status@1 object:
#   {"schema": "mill/status@1", "state": "success|failure|pending|none", "url": PR html link,
#    "mergeable": "mergeable|conflicting", "draft": PR draft flag (only when the API reports one),
#    "checks": [{"name", "url", "state", "summary" (failures only), "log" (failing log lines)}]}
# "mergeable" and "draft" are left out when there is no open PR. Bitbucket has no mergeable flag:
# the PR is "conflicting" when its diffstat holds a file with status "merge conflict", else
# "mergeable".
# "checks" leaves out the build statuses mill posts itself (key mill-... or name mill/...):
# mill/merge-order says nothing about CI, and right after a push it is the only status, so counting
# it would report success before CI has started. A head with only mill's statuses has state none.
# For a failing Bitbucket Pipelines status (url .../results/<build number>) "log" holds the parts
# of the logs of the pipeline's failed steps that name a failure: for each line containing
# "--- FAIL", "panic:", "FAIL<tab>" or "##[error]", the 15 lines before it and the 5 after,
# overlapping parts merged, in log order with a line "..." where lines are left out, cut to 4096
# bytes on a line boundary keeping the first lines. When no line matches it holds the last 60 lines
# of those logs, cut to 4096 bytes keeping the last lines. When a log cannot be fetched the check
# has no "log" and the hook only warns on stderr.
# A status document with "ci_probe": true names a CI probe branch that has no PR: the hook
# reports the CI state of head_sha, skips the pull request lookup and prints "url": "".
# On ready it finds the open PR from review_branch, PUTs it with "draft": false and prints its
# links.html.href; no open PR is an error.
# On stale it posts the build status FAILED with key mill-merge-order, name mill/merge-order and
# description "stale base: wait for mill to re-publish" on head_sha (url: the PR's link, else the
# commit's page) and prints nothing; a refused status only warns, as on update.
# On rerun it starts a new pipeline for head_sha on review_branch through the Pipelines API
# (POST /repositories/<repo>/pipelines/ with a pipeline_ref_target) and prints the PR's
# links.html.href (nothing when there is no open PR); an API error exits non-zero.
# On pr-state it prints the newest PR (any state) from the query's branch as one mill/pr-state@1
# object: {"schema", "number", "state": "open|merged|closed|none", "target": destination branch,
# "url"}; MERGED is merged, DECLINED and SUPERSEDED are closed, OPEN is open, and no PR is none
# with number 0. On pr-list it prints {"schema": "mill/pr-list@1", "prs": [{"number", "branch",
# "target", "url", "title"}]}: the OPEN PRs whose source branch matches branch_pattern (a shell
# case glob).
# On pr-comments it lists the comments on PR "pr" of the query (else the open PR from "branch";
# with no PR it prints an empty list) as {"schema": "mill/pr-comments@1", "comments": [{"id",
# "author", "created_at", "url", "path", "line", "body", "confirmed"}]}, oldest first: id is the
# comment id, author the display name (else nickname), created_at its created_on, url its
# links.html.href, body its content.raw. Inline (code) comments add path (inline.path) and line
# (inline.to, else inline.from); others have neither. Deleted comments are skipped; all pages
# are read. "Me" is the account of the token (GET /user, matched by uuid). A reply of mine
# (parent.id set) whose content, leading whitespace removed, starts with "/mill fix" followed by
# whitespace or its end confirms its parent and is itself not listed; such a reply by anyone
# else confirms nothing and is listed. My other comments are listed like any other.
# An API error exits non-zero with a "bitbucket hook: ..." message on stderr.

set -eu

api=${MILL_BITBUCKET_API:-https://api.bitbucket.org/2.0}
api=${api%/}

die() {
	echo "bitbucket hook: $*" >&2
	exit 1
}

if [ "${MILL_HOOK_CHECK:-}" = 1 ]; then
	command -v curl >/dev/null 2>&1 || die "curl not found: install curl"
	command -v jq >/dev/null 2>&1 || die "jq not found: install jq"
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/mill-bb-hook.XXXXXX") || die "cannot create a temporary directory"
trap 'rm -rf "$tmp"' EXIT

# repo_from_url URL: prints workspace/repo for a Bitbucket SSH or HTTPS remote URL.
repo_from_url() {
	path=$1
	case $path in
	git@*:*) path=${path#*:} ;;
	ssh://*) path=${path#ssh://}; path=${path#*/} ;;
	https://* | http://*) path=${path#*://}; path=${path#*/} ;;
	*) return 1 ;;
	esac
	path=${path%/}
	path=${path%.git}
	case $path in
	*/*/* | /* | */ | "") return 1 ;;
	*/*) printf '%s\n' "$path" ;;
	*) return 1 ;;
	esac
}

# config_quote VALUE: prints VALUE with \ and " escaped for a double-quoted curl config value.
# printf is a shell builtin, so VALUE never appears in another process's arguments.
config_quote() {
	printf '%s' "$1" | sed 's/[\\"]/\\&/g'
}

# auth_config: prints the curl config line carrying the credentials.
auth_config() {
	token=$(config_quote "$BITBUCKET_TOKEN") || return 1
	if [ -n "${BITBUCKET_USER:-}" ]; then
		user=$(config_quote "$BITBUCKET_USER") || return 1
		printf 'user = "%s:%s"\n' "$user" "$token"
	else
		printf 'header = "Authorization: Bearer %s"\n' "$token"
	fi
}

# api_call METHOD PATH [JSON-BODY]: prints the response body; fails on any HTTP error with the
# status and the response message.
api_call() {
	m=$1
	u="$api$2"
	shift 2
	api_call_url "$m" "$u" "$@"
}

# api_call_url METHOD URL [JSON-BODY]: api_call for an absolute URL (a page's next link).
api_call_url() {
	api_request "$@"
	case $status in
	2??) cat "$out" ;;
	*)
		msg=$(jq -r '.error.message // .message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		die "$method $url failed: HTTP $status: $msg"
		;;
	esac
}

# api_request METHOD URL [JSON-BODY]: sends the request and sets status to the HTTP status code,
# leaving the response body in $out; fails only when curl cannot reach the API.
api_request() {
	method=$1
	url=$2
	out="$tmp/response"
	has_body=0
	if [ $# -ge 3 ]; then
		printf '%s' "$3" >"$tmp/request"
		has_body=1
	fi
	set -- -sS -o "$out" -w '%{http_code}' -X "$method" -H "Accept: application/json"
	if [ "${api_follow:-}" = 1 ]; then
		set -- "$@" -L
	fi
	if [ "$has_body" = 1 ]; then
		set -- "$@" -H "Content-Type: application/json" --data-binary "@$tmp/request"
	fi
	# The credentials go to curl as a config on stdin, never on its command line (visible in ps).
	auth=$(auth_config) || die "cannot build the curl auth config"
	status=$(curl -K - "$@" "$url" <<EOF
$auth
EOF
) || die "$method $url failed: curl could not reach the API (check MILL_BITBUCKET_API and the network)"
}

# api_get_soft PATH: GETs PATH in a subshell, following redirects, and leaves the response body
# in $tmp/response; returns 1 (without exiting) on a non-2xx answer or when curl fails.
api_get_soft() {
	(
		api_follow=1
		api_request GET "$api$1"
		case $status in
		2??) ;;
		*) exit 1 ;;
		esac
	)
}

# pipeline_log BUILD: leaves the logs of the failed steps of the pipeline with build number BUILD
# in $tmp/joblog; returns 1 when the pipeline, its steps or a step log cannot be fetched.
pipeline_log() {
	api_get_soft "/repositories/$repo/pipelines/$1" || return 1
	pipeline_uuid=$(jq -r '.uuid // empty' "$tmp/response") || return 1
	[ -n "$pipeline_uuid" ] || return 1
	pipeline_path="/repositories/$repo/pipelines/$(urlencode "$pipeline_uuid")"
	api_get_soft "$pipeline_path/steps/?pagelen=100" || return 1
	jq -r '(.values // [])[] | select(.state.result.name == "FAILED" or .state.result.name == "ERROR") | .uuid // empty' \
		"$tmp/response" >"$tmp/steps" || return 1
	[ -s "$tmp/steps" ] || return 1
	: >"$tmp/joblog"
	while read -r step_uuid; do
		api_get_soft "$pipeline_path/steps/$(urlencode "$step_uuid")/log" || return 1
		cat "$tmp/response" >>"$tmp/joblog" || return 1
	done <"$tmp/steps"
}

# api_try METHOD PATH WHAT PERMISSION [JSON-BODY]: sends the request, leaving the response body in
# $out; on a non-2xx answer prints a warning that WHAT failed and that the token needs PERMISSION,
# and carries on. Fails only when curl cannot reach the API.
api_try() {
	try_method=$1
	try_path=$2
	try_what=$3
	try_perm=$4
	shift 4
	api_request "$try_method" "$api$try_path" "$@"
	case $status in
	2??) return 0 ;;
	esac
	warn_refused "$try_what" "$try_perm"
}

# warn_refused WHAT PERMISSION: prints the warning for the refused request whose status and body
# api_request left in $status and $out.
warn_refused() {
	msg=$(jq -r '.error.message // .message // empty' "$out" 2>/dev/null) || msg=""
	[ -n "$msg" ] || msg=$(cat "$out")
	echo "bitbucket hook: warning: $1 failed (HTTP $status: $msg): give the token $2 on $repo" >&2
}

# try_all_values PATH WHAT PERMISSION: all_values that writes the array to $tmp/values; on a
# non-2xx answer prints a warning (see warn_refused) and returns 1. Fails only when curl cannot reach
# the API or a page is not the expected JSON.
try_all_values() {
	page_url="$api$1"
	pages="$tmp/pages"
	: >"$pages"
	while [ -n "$page_url" ]; do
		case $page_url in
		"$api"/*) ;;
		*) die "the next page link $page_url is not under $api: refusing to send the token there" ;;
		esac
		api_request GET "$page_url"
		case $status in
		2??) ;;
		*)
			warn_refused "$2" "$3"
			return 1
			;;
		esac
		jq -c '.values // []' "$out" >>"$pages" || die "unexpected response from GET $page_url"
		page_url=$(jq -r '.next // empty' "$out") || die "unexpected response from GET $page_url"
	done
	jq -s 'add // []' "$pages" >"$tmp/values" || die "cannot combine the pages of $1"
}

urlencode() {
	jq -rn --arg v "$1" '$v | @uri'
}

# find_pr BRANCH: prints the id of the open PR from BRANCH, or nothing.
find_pr() {
	query=$(jq -rn --arg b "$1" '"source.branch.name=" + ($b | tojson) + " AND state=\"OPEN\""')
	q=$(urlencode "$query")
	list=$(api_call GET "/repositories/$repo/pullrequests?q=$q")
	printf '%s' "$list" | jq -r '(.values // []) | if length > 0 then .[0].id else empty end' ||
		die "unexpected response listing pull requests for $1"
}

# find_pr_url BRANCH: prints the html link of the open PR from BRANCH, or nothing.
find_pr_url() {
	query=$(jq -rn --arg b "$1" '"source.branch.name=" + ($b | tojson) + " AND state=\"OPEN\""')
	q=$(urlencode "$query")
	list=$(api_call GET "/repositories/$repo/pullrequests?q=$q")
	printf '%s' "$list" | jq -r '(.values // []) | if length > 0 then .[0].links.html.href // empty else empty end' ||
		die "unexpected response listing pull requests for $1"
}

# find_pr_id BRANCH: prints the id of the open PR from BRANCH, or nothing.
find_pr_id() {
	query=$(jq -rn --arg b "$1" '"source.branch.name=" + ($b | tojson) + " AND state=\"OPEN\""')
	q=$(urlencode "$query")
	list=$(api_call GET "/repositories/$repo/pullrequests?q=$q")
	printf '%s' "$list" | jq -r '(.values // []) | if length > 0 then .[0].id // empty else empty end' ||
		die "unexpected response listing pull requests for $1"
}

# all_values PATH: prints one JSON array of the values of every page, following each next link.
all_values() {
	page_url="$api$1"
	pages="$tmp/pages"
	: >"$pages"
	while [ -n "$page_url" ]; do
		case $page_url in
		"$api"/*) ;;
		*) die "the next page link $page_url is not under $api: refusing to send the token there" ;;
		esac
		page=$(api_call_url GET "$page_url")
		printf '%s' "$page" | jq -c '.values // []' >>"$pages" ||
			die "unexpected response from GET $page_url"
		page_url=$(printf '%s' "$page" | jq -r '.next // empty') ||
			die "unexpected response from GET $page_url"
	done
	jq -s 'add // []' "$pages" || die "cannot combine the pages of $1"
}

# newest_pr BRANCH: prints the newest PR (any state) from BRANCH as a mill/pr-state@1 object.
newest_pr() {
	query=$(jq -rn --arg b "$1" '"source.branch.name=" + ($b | tojson)')
	q=$(urlencode "$query")
	prs=$(all_values "/repositories/$repo/pullrequests?q=$q&state=OPEN&state=MERGED&state=DECLINED&state=SUPERSEDED&pagelen=50")
	# The newest PR (highest id) of the branch decides; an unknown state is an error.
	printf '%s' "$prs" | jq '
		max_by(.id) as $pr
		| {schema: "mill/pr-state@1"}
		+ if $pr == null then {number: 0, state: "none", target: "", url: ""}
		  else {number: $pr.id,
			state: (if $pr.state == "MERGED" then "merged"
				elif $pr.state == "DECLINED" or $pr.state == "SUPERSEDED" then "closed"
				elif $pr.state == "OPEN" then "open"
				else error("unknown pull request state \($pr.state)") end),
			target: ($pr.destination.branch.name // ""), url: ($pr.links.html.href // "")} end' ||
		die "unexpected response listing the pull requests of $1"
}

need_token() {
	[ -n "${BITBUCKET_TOKEN:-}" ] ||
		die "set BITBUCKET_TOKEN (and BITBUCKET_USER for basic auth) and list them in hook_env"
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
	if [ -z "$remote_url" ]; then
		remote_url=$(git remote get-url "${MILL_REMOTE:-origin}" 2>/dev/null) ||
			die "cannot read the remote URL: run inside the repository or set MILL_REMOTE"
	fi
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	info=$(api_call GET "/repositories/$repo")
	default=$(printf '%s' "$info" | jq -r '.mainbranch.name // empty') ||
		die "unexpected response reading $repo"

	# An empty pull request: Bitbucket answers 400 (missing fields) only when the token may
	# create pull requests, so nothing is ever created.
	api_request POST "$api/repositories/$repo/pullrequests" '{}'
	case $status in
	400) ;;
	401 | 403) die "the token cannot create pull requests: give it Pull requests: Write on $repo" ;;
	*) die "POST /repositories/$repo/pullrequests (permission probe) answered HTTP $status, want 400: check the token and MILL_BITBUCKET_API" ;;
	esac

	# An empty build status on the main branch: Bitbucket answers 400 (missing fields) only when
	# the token may set build statuses, so nothing is ever created. A refusal only warns: the hook
	# still publishes PRs, they just get no mill/merge-order status.
	statuses_ok=""
	if [ -n "$default" ]; then
		main_path=$(urlencode "$default")
		api_request POST "$api/repositories/$repo/commit/$main_path/statuses/build" '{}'
		case $status in
		400) statuses_ok="; token may set build statuses" ;;
		401 | 403)
			echo "bitbucket hook: warning: the token cannot set build statuses (HTTP $status): give it Repositories: Write on $repo; stacked PRs will get no mill/merge-order status" >&2
			;;
		*)
			echo "bitbucket hook: warning: could not confirm the token can set build statuses (HTTP $status): check the token and MILL_BITBUCKET_API; it needs Repositories: Write on $repo for the mill/merge-order status of stacked PRs" >&2
			;;
		esac
	else
		echo "bitbucket hook: warning: could not confirm the token can set build statuses: GET /repositories/$repo did not name the main branch; it needs Repositories: Write on $repo for the mill/merge-order status of stacked PRs" >&2
	fi

	if [ "${MILL_HOOK_EVENT:-}" = status ]; then
		[ -n "$default" ] ||
			die "GET /repositories/$repo did not name the main branch: check the token's access to $repo"
		branch_path=$(urlencode "$default")
		api_request GET "$api/repositories/$repo/commit/$branch_path/statuses"
		[ "$status" = 200 ] ||
			die "the token cannot read commit statuses (HTTP $status): give it Repositories: Read and Pipelines: Read on $repo"
	fi
	echo "bitbucket hook: ok ($repo; token may create pull requests$statuses_ok)"
	exit 0
fi

need_token
input=$(cat)
field() {
	printf '%s' "$input" | jq -r --arg k "$1" '.[$k] // empty' || die "stdin is not valid mill/hook@1 JSON"
}
remote_url=$(field remote_url)
branch=$(field review_branch)
event=${MILL_HOOK_EVENT:-$(field event)}

if [ "$event" = pr-state ] || [ "$event" = pr-list ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the $event query"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	if [ "$event" = pr-state ]; then
		query_branch=$(field branch)
		[ -n "$query_branch" ] || die "branch missing from the pr-state query"
		newest_pr "$query_branch"
		exit 0
	fi
	pattern=$(field branch_pattern)
	[ -n "$pattern" ] || die "branch_pattern missing from the pr-list query"
	prs=$(all_values "/repositories/$repo/pullrequests?state=OPEN&pagelen=50")
	# One line per open PR: its source branch, a tab, its mill/pr-list@1 entry (git refuses
	# control characters in branch names, and tojson escapes them).
	printf '%s' "$prs" | jq -r '.[]
		| select(.state == "OPEN")
		| .source.branch.name + "\t" + ({number: .id, branch: .source.branch.name,
			target: (.destination.branch.name // ""), url: (.links.html.href // ""),
			title: (.title // "")} | tojson)' >"$tmp/candidates" ||
		die "unexpected response listing the open pull requests of $repo"
	tab=$(printf '\t')
	: >"$tmp/prs"
	while IFS=$tab read -r ref entry; do
		# The pattern is a shell glob on purpose.
		# shellcheck disable=SC2254
		case $ref in
		$pattern) printf '%s\n' "$entry" >>"$tmp/prs" ;;
		esac
	done <"$tmp/candidates"
	jq -s '{schema: "mill/pr-list@1", prs: .}' "$tmp/prs" || die "cannot build the mill/pr-list@1 answer"
	exit 0
fi

if [ "$event" = pr-comments ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the pr-comments query"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	number=$(field pr)
	if [ -z "$number" ] || [ "$number" = 0 ]; then
		query_branch=$(field branch)
		[ -n "$query_branch" ] || die "pr and branch missing from the pr-comments query: give one of them"
		number=$(find_pr "$query_branch")
		if [ -z "$number" ]; then
			jq -n '{schema: "mill/pr-comments@1", comments: []}'
			exit 0
		fi
	fi
	case $number in
	*[!0-9]*) die "pr in the pr-comments query is not a pull request number: $number" ;;
	esac
	user=$(api_call GET /user)
	printf '%s' "$user" >"$tmp/user.json"
	me=$(jq -r '.uuid // .account_id // empty' "$tmp/user.json") ||
		die "unexpected response reading the authenticated user"
	[ -n "$me" ] || die "GET /user did not name the authenticated user: check BITBUCKET_TOKEN"
	all_values "/repositories/$repo/pullrequests/$number/comments?pagelen=100" >"$tmp/comments.json"
	jq --arg me "$me" '
		def is_fix: (.content.raw // "") | gsub("^\\s+"; "") | test("^/mill fix(\\s|$)");
		def mine: ((.user.uuid // .user.account_id // "") == $me);
		def fix_reply: mine and is_fix and (.parent.id != null);
		map(select(.deleted != true)) as $all
		| [$all[] | select(fix_reply) | .parent.id] as $fixed
		| [$all[] | select(fix_reply | not)
			| . as $c
			| {id: "\(.id)", author: (.user.display_name // .user.nickname // ""),
			   created_at: (.created_on // ""), url: (.links.html.href // "")}
			+ (if (($c.inline.path // "") != "") then {path: $c.inline.path} else {} end)
			+ (($c.inline.to // $c.inline.from) as $l | if $l != null then {line: $l} else {} end)
			+ {body: ($c.content.raw // ""), confirmed: any($fixed[]; . == $c.id)}]
		| sort_by(.created_at)
		| {schema: "mill/pr-comments@1", comments: .}' "$tmp/comments.json" ||
		die "unexpected comments on pull request #$number"
	exit 0
fi

if [ "$event" = status ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	sha_path=$(urlencode "$head_sha")
	statuses=$(all_values "/repositories/$repo/commit/$sha_path/statuses")
	# A CI probe branch has no PR: report its head's state and print url "".
	ci_probe=$(field ci_probe)
	pr_url=""
	if [ "$ci_probe" != true ] && [ -n "$branch" ]; then
		pr_url=$(find_pr_url "$branch")
	fi
	# The forge's own view of the open PR: its draft flag (when the API reports one) and whether
	# its diff has a merge conflict.
	pr_draft=""
	pr_mergeable=""
	if [ -n "$pr_url" ]; then
		number=$(find_pr_id "$branch")
		[ -n "$number" ] || die "pull request $pr_url vanished while reading its state"
		case $number in
		*[!0-9]*) die "pull request id $number of $pr_url is not a number" ;;
		esac
		pr=$(api_call GET "/repositories/$repo/pullrequests/$number")
		pr_draft=$(printf '%s' "$pr" | jq -r 'if (.draft | type) == "boolean" then (.draft | tostring) else "" end') ||
			die "unexpected response reading pull request #$number"
		all_values "/repositories/$repo/pullrequests/$number/diffstat?pagelen=100" >"$tmp/diffstat.json"
		pr_mergeable=$(jq -r 'if any(.[]; .status == "merge conflict") then "conflicting" else "mergeable" end' "$tmp/diffstat.json") ||
			die "unexpected diffstat of pull request #$number"
	fi
	jq -n --argjson statuses "$statuses" --arg url "$pr_url" --arg probe "$ci_probe" \
		--arg draft "$pr_draft" --arg mergeable "$pr_mergeable" '
		# cut: s cut to at most n bytes of UTF-8, on a character boundary.
		def cut($n):
			reduce explode[] as $c ({len: 0, out: [], full: false};
				if .full then .
				else ($c | if . < 128 then 1 elif . < 2048 then 2 elif . < 65536 then 3 else 4 end) as $w
					| if .len + $w > $n then .full = true else .len += $w | .out += [$c] end
				end)
			| .out | implode;
		# An unknown state is pending: it never counts as success.
		def status_state:
			if . == "FAILED" or . == "STOPPED" then "failure"
			elif . == "SUCCESSFUL" then "success"
			else "pending" end;
		# The statuses mill posts itself are not CI: they never count as checks.
		[$statuses[]
			| select(((.key // "") | startswith("mill-")) or ((.name // "") | startswith("mill/")) | not)
			| (.state | status_state) as $s
			| {name: (.name // .key // ""), url: (.url // ""), state: $s}
			+ (if $s == "failure" then {summary: ((.description // "") | cut(2048))} else {} end)
			# A failing Bitbucket Pipelines build: its build number, for the log fetch below.
			+ (if $s == "failure" then
				([(.url // "") | capture("/results/(?<build>[0-9]+)")][0].build // null) as $build
				| if $build != null then {_build: $build} else {} end
			  else {} end)
		] as $checks
		| {
			schema: "mill/status@1",
			state: (if any($checks[]; .state == "failure") then "failure"
				elif any($checks[]; .state == "pending") then "pending"
				elif ($checks | length) > 0 then "success"
				else "none" end),
			checks: $checks
		}
		+ (if $url != "" or $probe == "true" then {url: $url} else {} end)
		+ (if $draft != "" then {draft: ($draft == "true")} else {} end)
		+ (if $mergeable != "" then {mergeable: $mergeable} else {} end)' >"$tmp/status.json" ||
		die "unexpected response reading the statuses of $head_sha"
	# The failing log lines of each failing pipeline: the lines around each failure the
	# logs of its failed steps name, else their last 60 lines, cut to 4096 bytes on a line
	# boundary. A log that cannot be fetched is left out with a warning.
	jq -r '.checks | to_entries[] | select(.value._build != null) | "\(.key) \(.value._build)"' \
		"$tmp/status.json" >"$tmp/builds" || die "cannot list the failing pipelines of $head_sha"
	while read -r index build; do
		if pipeline_log "$build" && jq -Rs --argjson i "$index" --slurpfile doc "$tmp/status.json" '
			# cut_lines: the first lines of the input array that fit in 4096 bytes.
			def cut_lines:
				reduce .[] as $line ({len: 0, out: [], full: false};
					if .full then .
					else ($line | utf8bytelength + 1) as $w
						| if .len + $w > 4096 then .full = true else .len += $w | .out += [$line] end
					end)
				| .out;
			def names_failure: contains("--- FAIL") or contains("panic:") or contains("FAIL\t") or contains("##[error]");
			(split("\n") | if .[-1] == "" then .[:-1] else . end) as $lines
			| [range($lines | length) | select($lines[.] | names_failure)] as $hits
			| (if ($hits | length) > 0 then
					# next is the first line after the windows so far; an overlapping window starts there.
					[foreach $hits[] as $hit ({next: 0};
						.next as $prev
						| .from = ([$prev, $hit - 15] | max)
						| .gap = ($prev > 0 and .from > $prev)
						| .next = ([$hit + 6, ($lines | length)] | min);
						(if .gap then "..." else empty end), $lines[.from:.next][])]
					| cut_lines
				else $lines[-60:] | reverse | cut_lines | reverse end
				| join("\n")) as $log
			| $doc[0] | if $log != "" then .checks[$i].log = $log else . end' \
			"$tmp/joblog" >"$tmp/status.next"; then
			mv "$tmp/status.next" "$tmp/status.json" || die "cannot update the status document"
		else
			echo "bitbucket hook: warning: could not read the step logs of pipeline $build; the check is reported without its log lines" >&2
		fi
	done <"$tmp/builds"
	jq 'del(.checks[]._build)' "$tmp/status.json" || die "cannot print the status document"
	exit 0
fi

if [ "$event" = ready ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$branch" ] || die "review_branch missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	id=$(find_pr "$branch")
	[ -n "$id" ] || die "no open pull request from $branch to mark ready for review: publish the task first"
	resp=$(api_call PUT "/repositories/$repo/pullrequests/$id" '{"draft": false}')
	pr_url=$(printf '%s' "$resp" | jq -r '.links.html.href // empty') ||
		die "unexpected response marking pull request #$id ready for review"
	[ -z "$pr_url" ] || printf '%s\n' "$pr_url"
	exit 0
fi

if [ "$event" = stale ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	# Bitbucket wants a url on every build status: the PR's, else the commit's.
	status_url=""
	if [ -n "$branch" ]; then
		status_url=$(find_pr_url "$branch")
	fi
	[ -n "$status_url" ] || status_url="https://bitbucket.org/$repo/commits/$head_sha"
	# The same key as on publish/update, so the failure replaces the earlier mill/merge-order status.
	payload=$(jq -n --arg url "$status_url" '{state: "FAILED", key: "mill-merge-order", name: "mill/merge-order",
		description: "stale base: wait for mill to re-publish", url: $url}') ||
		die "cannot build the mill/merge-order status"
	sha_path=$(urlencode "$head_sha")
	# A refused status only warns, as on update.
	api_try POST "/repositories/$repo/commit/$sha_path/statuses/build" \
		"setting the mill/merge-order status on $head_sha" "Repositories: Write" "$payload"
	exit 0
fi

if [ "$event" = rerun ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$branch" ] || die "review_branch missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"
	# A new run of the review branch's pipeline at the published commit.
	payload=$(jq -n --arg ref "$branch" --arg sha "$head_sha" '{target: {type: "pipeline_ref_target",
		ref_type: "branch", ref_name: $ref, commit: {type: "commit", hash: $sha}}}') ||
		die "cannot build the pipeline request"
	api_request POST "$api/repositories/$repo/pipelines/" "$payload"
	case $status in
	2??) ;;
	*)
		msg=$(jq -r '.error.message // .message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		die "re-running CI failed: starting a pipeline for $head_sha on $branch: POST $url: HTTP $status: $msg; give the token Pipelines: Write on $repo and check that Pipelines is enabled"
		;;
	esac
	pr_url=$(find_pr_url "$branch")
	[ -z "$pr_url" ] || printf '%s\n' "$pr_url"
	exit 0
fi

base=$(field base_branch)
title=$(field title)
description=$(field description)
parent_branch=$(field parent_review_branch)
head_sha=$(field head_sha)

[ -n "$remote_url" ] || die "remote_url missing from the hook input"
[ -n "$branch" ] || die "review_branch missing from the hook input"
[ -n "$base" ] || die "base_branch missing from the hook input"
repo=$(repo_from_url "$remote_url") || die "cannot parse workspace/repo from remote URL $remote_url"

# merge_first: the task's published or landed dependencies, one JSON object per line, each
# with "task" (the PR task text; #N, or the review branch when the PR number is unknown).
merge_first=$(printf '%s' "$input" | jq -c '(.merge_first // [])[]
	| (if (.pr_number // 0) > 0 then "#\(.pr_number)" else .review_branch end) as $label
	| {label: $label, task: "Merge \($label) (\(.task_id // "")) first",
	   review_branch: (.review_branch // ""), landed: (.landed == true)}') ||
	die "merge_first in the hook input is not a list of objects"
if [ -n "$merge_first" ]; then
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
fi

body=$description
if [ -n "$parent_branch" ]; then
	parent=$(find_pr "$parent_branch")
	if [ -n "$parent" ]; then
		stacked="Stacked on #$parent: merge that first"
	else
		stacked="Stacked on $parent_branch"
	fi
	body=$(printf '%s\n\n%s' "$stacked" "$description")
fi

draft=true
if [ "${MILL_BITBUCKET_DRAFT:-}" = 0 ]; then
	draft=false
fi

id=$(find_pr "$branch")
if [ -z "$id" ] && [ "$event" = update ]; then
	# The PR may have been merged while mill re-published the branch: never open a second one.
	repo_base=$(field repo_base_branch)
	[ -n "$repo_base" ] || repo_base=$base
	newest=$(newest_pr "$branch")
	merged=$(printf '%s' "$newest" | jq -r --arg base "$repo_base" \
		'select(.state == "merged" and .target == $base) | .number') ||
		die "unexpected response listing the pull requests of $branch"
	if [ -n "$merged" ]; then
		echo "pull request #$merged of $branch was already merged into $repo_base; no new pull request opened"
		exit 0
	fi
fi
if [ -n "$id" ]; then
	payload=$(jq -n --arg base "$base" --arg title "$title" --arg body "$body" \
		'{title: $title, description: $body, destination: {branch: {name: $base}}}')
	resp=$(api_call PUT "/repositories/$repo/pullrequests/$id" "$payload")
else
	payload=$(jq -n --arg head "$branch" --arg base "$base" --arg title "$title" --arg body "$body" \
		--argjson draft "$draft" \
		'{title: $title, description: $body, source: {branch: {name: $head}}, destination: {branch: {name: $base}}, draft: $draft}')
	resp=$(api_call POST "/repositories/$repo/pullrequests" "$payload")
fi
pr_url=$(printf '%s' "$resp" | jq -r '.links.html.href // empty') ||
	die "unexpected response writing the pull request from $branch"

if [ -n "$merge_first" ]; then
	pr_id=$(printf '%s' "$resp" | jq -r '.id // empty') ||
		die "unexpected response writing the pull request from $branch"
	[ -n "$pr_id" ] || die "the pull request response from $branch carries no id"
	tasks_path="/repositories/$repo/pullrequests/$pr_id/tasks"
	# A new PR has no tasks; an existing one may hold them from an earlier run. A refused task
	# call only warns: the PR itself is published.
	tasks='[]'
	tasks_ok=1
	if [ -n "$id" ]; then
		if try_all_values "$tasks_path" "listing the tasks of pull request #$pr_id" "Pull requests: Write"; then
			tasks=$(cat "$tmp/values")
		else
			tasks_ok=0
			echo "bitbucket hook: warning: skipped resolving and creating the tasks of pull request #$pr_id" >&2
		fi
	fi
	if [ "$tasks_ok" = 1 ]; then
		# Resolve the open task of each landed dependency (matched by exact content).
		resolve=$(printf '%s\n' "$merge_first" | jq -rs --argjson tasks "$tasks" '
			[.[] | select(.landed) | .task] as $landed
			| $tasks[] | select(.state != "RESOLVED" and ((.content.raw // "") as $c | $landed | index([$c]) != null))
			| .id') || die "cannot match the tasks of pull request #$pr_id"
		for task_id in $resolve; do
			api_try PUT "$tasks_path/$task_id" "resolving task $task_id of pull request #$pr_id" \
				"Pull requests: Write" '{"state": "RESOLVED"}'
		done
		# Create the task of each dependency that has not landed and has none yet.
		printf '%s\n' "$merge_first" | jq -c --argjson tasks "$tasks" '
			[$tasks[] | .content.raw // ""] as $have
			| .task as $task
			| select((.landed | not) and ($have | index([$task]) == null))
			| {content: {raw: .task}}' >"$tmp/new-tasks" ||
			die "cannot build the tasks of pull request #$pr_id"
		while IFS= read -r task; do
			api_try POST "$tasks_path" "creating a task on pull request #$pr_id" \
				"Pull requests: Write" "$task"
		done <"$tmp/new-tasks"
	fi

	# mill/merge-order: INPROGRESS while the PR targets a dependency's review branch, SUCCESSFUL
	# once it targets the base branch.
	payload=$(printf '%s\n' "$merge_first" | jq -s --arg base "$base" --arg parent "$parent_branch" --arg url "$pr_url" '
		(map(select(.landed | not))) as $waiting
		| if $base == $parent or any(.[]; .review_branch == $base) then
			{state: "INPROGRESS",
			 description: ("waits for " + (if ($waiting | length) > 0 then ($waiting | map(.label) | join(", ")) else $base end))}
		  else {state: "SUCCESSFUL", description: "targets the base branch"} end
		| . + {key: "mill-merge-order", name: "mill/merge-order", url: $url}') ||
		die "cannot build the mill/merge-order status"
	sha_path=$(urlencode "$head_sha")
	# A refused status only warns: the PR itself is published.
	api_try POST "/repositories/$repo/commit/$sha_path/statuses/build" \
		"setting the mill/merge-order status on $head_sha" "Repositories: Write" "$payload"
fi
[ -z "$pr_url" ] || printf '%s\n' "$pr_url"
