#!/bin/sh
# Example mill hook (on_publish / on_update / status): opens or updates the GitHub pull request
# for a task's review branch, reports the CI state of its head commit, marks the PR ready for
# review, flags its stale base, re-runs its failed or cancelled CI, or answers the forge queries pr-state,
# pr-list and pr-comments.
# POSIX sh; needs only git, curl and jq.
#
# Input: the mill/hook@1 JSON document on stdin (mill/forge-query@1 for pr-state, pr-list and
# pr-comments).
# Environment:
#   GITHUB_TOKEN      token with pull requests read/write, for status commit statuses and
#                     checks read, for tasks with dependencies commit statuses write, and for
#                     rerun actions read/write (list it in hook_env); without statuses write
#                     the hook still publishes and only warns
#   MILL_GITHUB_API   API base URL (default https://api.github.com; GitHub Enterprise, tests)
#   MILL_GITHUB_DRAFT when 0, new PRs are created ready for review instead of as drafts
#   MILL_HOOK_EVENT   the event (publish, update, status, base-status, ready, stale, rerun, pr-state,
#                     pr-list, pr-comments); overrides the document's event
#   MILL_HOOK_CHECK   when 1, check the prerequisites and exit (mill doctor); it also probes
#                     commit status write by posting to the all-zero SHA, which creates no status
#                     (422 means allowed), and only warns on stderr when that is refused
#
# On publish/update it prints the PR's html_url. When merge_first is non-empty, the PR body gets a
# "Merge first" checklist ("- [ ] Merge #N (<task_id>) first"); an update of an open PR ticks the
# items that landed and leaves the rest of the body alone. Such a PR also gets a mill/merge-order
# commit status on head_sha: pending ("waits for #N") while it targets a dependency's review
# branch, success once it targets the base branch. When GitHub refuses that status (for example a
# token without Commit statuses: Read and write), the hook prints a "github hook: warning: ..."
# line on stderr, still prints the PR's html_url and exits 0. The draft flag is only ever set on
# create.
# On update, when the branch has no open PR and its newest PR was merged into the repository's
# base branch (repo_base_branch, else base_branch), the hook opens no PR, sets no status, prints
# one line saying so (without a URL) and exits 0.
# On status it prints one mill/status@1 object:
#   {"schema": "mill/status@1", "state": "success|failure|pending|none", "url": PR html_url,
#    "draft": PR isDraft, "mergeable": "mergeable|conflicting|unknown",
#    "checks": [{"name", "url", "state", "summary" (failures only), "log" (failing log lines)}]}
# A check whose newest run is cancelled stays pending (unless replaced, see below). When an annotation of that run (GET
# /repos/<repo>/check-runs/<id>/annotations) says "not acquired by Runner", the check also has
# "cancelled": "no-runner" (no runner picked the job up); every other cancelled run, such as one
# cancelled by a newer push or a concurrency group, has no "cancelled" field.
# On status (not base-status, not a ci_probe document) a completed, cancelled workflow run of
# head_sha with a cancelled check run (matched by check_suite_id or details_url
# .../actions/runs/<run>/) and no "not acquired by Runner" annotation is reported as one pending
# check per workflow, whether or not it is superseded or unexpanded: "name" is the workflow path
# (else its name), "url" the run's html_url. The cancelled job checks of those runs are left out.
# That check has "cancelled": "run" only when every listed workflow run of head_sha is completed
# (re-running could cancel an active run through a concurrency group). The following rule
# applies to the other cancelled check runs.
# A cancelled run without that annotation is left out of "checks" and "state" when its check suite
# belongs to a superseded workflow run (a newer run, by created_at then id, of the same workflow_id
# is listed by GET /repos/<repo>/actions/runs?head_sha=<sha>; runs matched by check_suite_id), or
# when completed runs named "<name> (...)" exist for its name (an unexpanded matrix job replaced by
# its legs). A failed workflow-runs lookup fails the hook.
# "draft" and "mergeable" are left out when there is no open PR. GitHub's MERGEABLE is
# "mergeable", CONFLICTING is "conflicting" and anything else (UNKNOWN) is "unknown".
# "checks" leaves out the commit statuses mill posts itself (context mill/...): mill/merge-order
# says nothing about CI, and right after a push it is the only status, so counting it would report
# success before CI has started. A head with only mill's statuses has state none.
# For a failing GitHub Actions job (details_url .../actions/runs/<run>/job/<job>) "log" holds the
# parts of the job log that name a failure: the whole block of each failing test (gotestsum's
# "=== FAIL: <pkg> <Test>" block up to the next "=== ", DONE or FAIL<tab> line, or from the test's
# first "<file>_test.go:N:" line after "=== RUN <Test>" through its "--- FAIL: <Test>" line), then
# for each other line containing "--- FAIL", "panic:", "FAIL<tab>" or "##[error]", the 15 lines
# before it and the 5 after, overlapping parts merged, in log order with a line "..." where lines
# are left out, cut to 4096 bytes on a line boundary. Each block always keeps the line that names its
# failing test ("--- FAIL: <Test>", or gotestsum's "=== FAIL: <pkg> <Test>") and each "FAIL<tab><pkg>" line, reserved first (when
# they alone do not fit, the first ones in log order are kept); then each block keeps its start (its
# _test.go:N: line and the lines after it), then the rest in log order, later blocks being cut before
# earlier ones.
# When no line matches it holds the last 60 lines of the job log, cut to
# 4096 bytes keeping the last lines. When the log cannot be fetched the check has no "log" and the
# hook only warns on stderr.
# A completed workflow run of head_sha that failed (failure or startup_failure) without any job
# (no check run points into it and its jobs list is empty) is a workflow file issue: it becomes a
# failure check named by the workflow path (.github/workflows/<file>), with the run's html_url and
# a summary telling to run actionlint on the file.
# On base-status it prints the same mill/status@1 object for the base branch's head_sha, with the
# same rules (newest result per check name, mill/... contexts left out, failing Actions job logs)
# but without looking up a pull request: "draft" and "mergeable" are left out and "url" is the
# html_url of the workflow run (.../actions/runs/<run>) of the first failing check, else of any
# check, "" when there is no check. It also leaves out the check runs and failed no-job workflow
# runs of workflow runs (listed for head_sha) whose event is schedule or workflow_dispatch: they do
# not gate a PR. Check runs matching no listed workflow run, and commit statuses, still count.
# A status document with "ci_probe": true names a CI probe branch that has no PR: the hook
# reports the CI state of head_sha, skips the pull request lookup and prints "url": "".
# On ready it finds the open PR from review_branch and, when it is a draft, marks it ready for
# review with the GraphQL mutation markPullRequestReadyForReview (the PR's node_id from the REST
# API; GraphQL at $MILL_GITHUB_API/graphql, or .../api/graphql for an .../api/v3 base); a PR
# that is already ready is left alone. Either way it prints the PR's html_url. No open PR is an
# error.
# On stale it posts the mill/merge-order commit status failure ("stale base: wait for mill to
# re-publish") on head_sha and prints nothing; a refused status only warns, as on update.
# On rerun it lists the GitHub Actions workflow runs of head_sha and asks GitHub to re-run the
# failed jobs (POST .../actions/runs/<run>/rerun-failed-jobs) of each run whose conclusion is
# failure and the whole run (POST .../actions/runs/<run>/rerun) of each whose conclusion is
# cancelled, then prints the html_url of the open PR from review_branch (nothing when
# there is none). Having neither a failed nor a cancelled run of head_sha is an error; a 403
# fails with "re-running CI failed: give the token Actions: Read and write on <repo>".
# On pr-state it prints the newest PR (any state) from the query's branch as one mill/pr-state@1
# object: {"schema", "number", "state": "open|merged|closed|none", "target": base.ref, "url"};
# merged when merged_at is set, closed when closed unmerged, none with number 0 when no PR exists.
# On pr-list it prints {"schema": "mill/pr-list@1", "prs": [{"number", "branch", "target", "url",
# "title"}]}: the open PRs whose head branch matches branch_pattern (a shell case glob).
# On pr-comments it lists the comments on PR "pr" of the query (else the open PR from "branch";
# with no PR it prints an empty list) as {"schema": "mill/pr-comments@1", "comments": [{"id",
# "author", "created_at", "url", "path", "line", "body", "confirmed"}]}, oldest first. Review
# (code) comments have id review-<id> plus path and line (line, else original_line; left out
# when GitHub has neither); conversation comments have id issue-<id> and no path or line. All
# pages of the comments and of their reactions are read.
# "Me" below is the login of GITHUB_TOKEN (GET /user). A "/mill fix" comment is one whose body,
# leading whitespace removed, starts with "/mill fix" followed by whitespace or its end.
# A comment is confirmed when any of these holds:
#   - I added a +1 reaction to it;
#   - review comment: a review comment of mine replying to it (in_reply_to_id) is a /mill fix
#     comment;
#   - conversation comment: a later (greater created_at) conversation comment of mine is a
#     /mill fix comment and either links the comment's html_url (as a URL token, so
#     #issuecomment-12 does not match #issuecomment-123), or quotes its whole body (its lines
#     starting with ">", markers removed, equal the comment's trimmed body), or its first line
#     is exactly "/mill fix <id>" or "/mill fix issue-<id>" with the comment's numeric id.
# My own comments are listed like any other, except marker-only ones: those whose lines, blank
# and quoted (">") lines left out, are a single "/mill fix" line with at most one word after it.
# An API error exits non-zero with a "github hook: ..." message on stderr.

set -eu

api=${MILL_GITHUB_API:-https://api.github.com}
api=${api%/}

die() {
	echo "github hook: $*" >&2
	exit 1
}

if [ "${MILL_HOOK_CHECK:-}" = 1 ]; then
	command -v curl >/dev/null 2>&1 || die "curl not found: install curl"
	command -v jq >/dev/null 2>&1 || die "jq not found: install jq"
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/mill-gh-hook.XXXXXX") || die "cannot create a temporary directory"
trap 'rm -rf "$tmp"' EXIT

# repo_from_url URL: prints owner/repo for a GitHub SSH or HTTPS remote URL.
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

# api_call METHOD PATH [JSON-BODY]: prints the response body; fails on any HTTP error with the
# status and the response message. The token reaches curl as a config on stdin (-K -), never on
# its command line, so other users cannot read it from the process list; the request body goes
# through a file because stdin carries that config.
api_call() {
	api_request "$@"
	case $status in
	2??) cat "$out" ;;
	*)
		msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		die "$method $url failed: HTTP $status: $msg"
		;;
	esac
}

# api_request METHOD PATH [JSON-BODY]: sends the request and sets status to the HTTP status code,
# leaving the response body in $out; fails only when curl cannot reach the API.
api_request() {
	method=$1
	url="$api$2"
	out="$tmp/response"
	if [ $# -ge 3 ]; then
		printf '%s' "$3" >"$tmp/request"
		status=$(curl -K - -sS -o "$out" -w '%{http_code}' -X "$method" \
			-H "Accept: application/vnd.github+json" \
			-H "X-GitHub-Api-Version: 2022-11-28" \
			-H "Content-Type: application/json" \
			--data-binary "@$tmp/request" "$url" <<EOF
header = "Authorization: Bearer $GITHUB_TOKEN"
EOF
		) || die "$method $url failed: curl could not reach the API (check MILL_GITHUB_API and the network)"
	else
		status=$(curl -K - -sS -o "$out" -w '%{http_code}' -X "$method" \
			-H "Accept: application/vnd.github+json" \
			-H "X-GitHub-Api-Version: 2022-11-28" \
			"$url" <<EOF
header = "Authorization: Bearer $GITHUB_TOKEN"
EOF
		) || die "$method $url failed: curl could not reach the API (check MILL_GITHUB_API and the network)"
	fi
}

# fetch_job_log JOB: leaves the log of the Actions job JOB in $tmp/joblog, following the
# redirect to the log download; fails (without exiting) when the log cannot be fetched.
fetch_job_log() {
	code=$(curl -K - -sS -L -o "$tmp/joblog" -w '%{http_code}' \
		-H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		"$api/repos/$repo/actions/jobs/$1/logs" <<EOF
header = "Authorization: Bearer $GITHUB_TOKEN"
EOF
	) || return 1
	case $code in
	2??) return 0 ;;
	*) return 1 ;;
	esac
}

# no_runner CHECK_RUN_ID: prints true when an annotation of the check run says no runner picked
# its job up, else false; each check run is read once.
no_runner() {
	if [ ! -f "$tmp/no-runner-$1" ]; then
		annotations=$(api_call GET "/repos/$repo/check-runs/$1/annotations?per_page=100") || exit 1
		answer=$(printf '%s' "$annotations" | jq -r 'if type != "array" then error("not a list") else . end
			| any(.[]; (.message // "") | contains("not acquired by Runner"))') ||
			die "unexpected response reading the annotations of check run $1"
		printf '%s\n' "$answer" >"$tmp/no-runner-$1"
	fi
	cat "$tmp/no-runner-$1"
}

urlencode() {
	jq -rn --arg v "$1" '$v | @uri'
}

# find_pr BRANCH: prints the number of the open PR from BRANCH, or nothing.
find_pr() {
	head=$(urlencode "$owner:$1")
	list=$(api_call GET "/repos/$repo/pulls?head=$head&state=open")
	printf '%s' "$list" | jq -r 'if type == "array" and length > 0 then .[0].number else empty end' ||
		die "unexpected response listing pull requests for $1"
}

# graphql PAYLOAD: prints the response of the GraphQL API, which lives at /graphql next to the
# REST API: /api/graphql on GitHub Enterprise.
graphql() {
	case $api in
	*/api/v3) graphql_api=${api%/v3} ;;
	*) graphql_api=$api ;;
	esac
	(
		api=$graphql_api
		api_call POST /graphql "$1"
	)
}

# find_pr_url BRANCH: prints the html_url of the open PR from BRANCH, or nothing.
find_pr_url() {
	head=$(urlencode "$owner:$1")
	list=$(api_call GET "/repos/$repo/pulls?head=$head&state=open")
	printf '%s' "$list" | jq -r 'if type == "array" and length > 0 then .[0].html_url // empty else empty end' ||
		die "unexpected response listing pull requests for $1"
}

# newest_pr BRANCH: prints the newest PR (any state) from BRANCH as a mill/pr-state@1 object.
newest_pr() {
	head=$(urlencode "$owner:$1")
	list=$(api_call GET "/repos/$repo/pulls?head=$head&state=all&per_page=100")
	# The newest PR (highest number) of the branch decides; an unknown state is an error.
	printf '%s' "$list" | jq '
		if type != "array" then error("not a list of pull requests") else . end
		| max_by(.number) as $pr
		| {schema: "mill/pr-state@1"}
		+ if $pr == null then {number: 0, state: "none", target: "", url: ""}
		  else {number: $pr.number,
			state: (if $pr.merged_at != null then "merged"
				elif $pr.state == "closed" then "closed"
				elif $pr.state == "open" then "open"
				else error("unknown pull request state \($pr.state)") end),
			target: ($pr.base.ref // ""), url: ($pr.html_url // "")} end' ||
		die "unexpected response listing the pull requests of $1"
}

# api_list PATH FILE: writes every item of the paginated list at PATH (100 per page; PATH has
# no query string) to FILE as one JSON array.
api_list() {
	: >"$tmp/items"
	list_page=1
	while :; do
		page_body=$(api_call GET "$1?per_page=100&page=$list_page")
		printf '%s' "$page_body" | jq -c 'if type != "array" then error("not a list") else .[] end' >>"$tmp/items" ||
			die "unexpected response reading $1: want a JSON list"
		list_count=$(printf '%s' "$page_body" | jq 'length') || die "unexpected response reading $1"
		[ "$list_count" -ge 100 ] || break
		list_page=$((list_page + 1))
	done
	jq -s '.' "$tmp/items" >"$2" || die "cannot collect the list $1"
}

need_token() {
	[ -n "${GITHUB_TOKEN:-}" ] || die "set GITHUB_TOKEN and list it in hook_env"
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
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	info=$(api_call GET "/repos/$repo")
	default=$(printf '%s' "$info" | jq -r '.default_branch // empty') ||
		die "unexpected response reading $repo"
	[ -n "$default" ] || die "GET /repos/$repo did not name the default branch: check the token's access to $repo"

	# A PR from a branch that does not exist: GitHub answers 422 only when the token may create
	# pull requests, so nothing is ever created.
	probe=mill-permission-probe-$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n') ||
		die "cannot read /dev/urandom for the probe branch name"
	payload=$(jq -n --arg head "$probe" --arg base "$default" \
		'{head: $head, base: $base, title: "mill permission probe"}')
	api_request POST "/repos/$repo/pulls" "$payload"
	case $status in
	422) ;;
	403 | 404) die "the token cannot create pull requests: give it Pull requests: Read and write on $repo" ;;
	*) die "POST /repos/$repo/pulls (permission probe) answered HTTP $status, want 422: check the token and MILL_GITHUB_API" ;;
	esac

	# A status on the all-zero SHA, which no repository holds: GitHub answers 422 only when the
	# token may set commit statuses, so nothing is ever created. A refusal only warns: the hook
	# still publishes PRs, they just get no mill/merge-order status.
	statuses_ok=""
	api_request POST "/repos/$repo/statuses/0000000000000000000000000000000000000000" \
		'{"state":"pending","context":"mill/permission-probe"}'
	case $status in
	422) statuses_ok="; token may set commit statuses" ;;
	403 | 404)
		echo "github hook: warning: the token cannot set commit statuses (HTTP $status): give it Commit statuses: Read and write on $repo; stacked PRs will get no mill/merge-order status" >&2
		;;
	*)
		echo "github hook: warning: could not confirm the token can set commit statuses (HTTP $status): check the token and MILL_GITHUB_API; it needs Commit statuses: Read and write on $repo for the mill/merge-order status of stacked PRs" >&2
		;;
	esac

	if [ "${MILL_HOOK_EVENT:-}" = status ]; then
		branch_path=$(urlencode "$default")
		api_request GET "/repos/$repo/commits/$branch_path/status"
		[ "$status" = 200 ] ||
			die "the token cannot read commit statuses (HTTP $status): give it Commit statuses: Read and Checks: Read on $repo"
	fi
	echo "github hook: ok ($repo; token may create pull requests$statuses_ok)"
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
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	owner=${repo%%/*}
	if [ "$event" = pr-state ]; then
		query_branch=$(field branch)
		[ -n "$query_branch" ] || die "branch missing from the pr-state query"
		newest_pr "$query_branch"
		exit 0
	fi
	pattern=$(field branch_pattern)
	[ -n "$pattern" ] || die "branch_pattern missing from the pr-list query"
	tab=$(printf '\t')
	: >"$tmp/prs"
	page=1
	while :; do
		list=$(api_call GET "/repos/$repo/pulls?state=open&per_page=100&page=$page")
		# One line per open PR: its head branch, a tab, its mill/pr-list@1 entry (git refuses
		# control characters in branch names, and tojson escapes them).
		printf '%s' "$list" | jq -r '
			if type != "array" then error("not a list of pull requests") else .[] end
			| select(.state == "open")
			| .head.ref + "\t" + ({number, branch: .head.ref, target: (.base.ref // ""),
				url: (.html_url // ""), title: (.title // "")} | tojson)' >"$tmp/page" ||
			die "unexpected response listing the open pull requests of $repo"
		while IFS=$tab read -r ref entry; do
			# The pattern is a shell glob on purpose.
			# shellcheck disable=SC2254
			case $ref in
			$pattern) printf '%s\n' "$entry" >>"$tmp/prs" ;;
			esac
		done <"$tmp/page"
		count=$(printf '%s' "$list" | jq 'length') || die "unexpected response listing the open pull requests of $repo"
		[ "$count" -ge 100 ] || break
		page=$((page + 1))
	done
	jq -s '{schema: "mill/pr-list@1", prs: .}' "$tmp/prs" || die "cannot build the mill/pr-list@1 answer"
	exit 0
fi

if [ "$event" = pr-comments ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the pr-comments query"
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	owner=${repo%%/*}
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
	me=$(printf '%s' "$user" | jq -r '.login // empty') || die "unexpected response reading the authenticated user"
	[ -n "$me" ] || die "GET /user did not name the authenticated user: check GITHUB_TOKEN"
	api_list "/repos/$repo/pulls/$number/comments" "$tmp/review.json"
	api_list "/repos/$repo/issues/$number/comments" "$tmp/issue.json"
	# The ids (review-<id>, issue-<id>) of the comments I gave a +1 reaction, one per line.
	: >"$tmp/plus"
	jq -r '.[] | "pulls review \(.id)"' "$tmp/review.json" >"$tmp/ids" ||
		die "unexpected review comments on pull request #$number"
	jq -r '.[] | "issues issue \(.id)"' "$tmp/issue.json" >>"$tmp/ids" ||
		die "unexpected conversation comments on pull request #$number"
	while read -r kind prefix id; do
		api_list "/repos/$repo/$kind/comments/$id/reactions" "$tmp/reactions.json"
		plus=$(jq -r --arg me "$me" 'any(.[]; .content == "+1" and .user.login == $me)' "$tmp/reactions.json") ||
			die "unexpected reactions on comment $id"
		if [ "$plus" = true ]; then
			printf '%s-%s\n' "$prefix" "$id" >>"$tmp/plus"
		fi
	done <"$tmp/ids"
	jq -n --arg me "$me" --slurpfile review "$tmp/review.json" --slurpfile issue "$tmp/issue.json" \
		--rawfile plus "$tmp/plus" '
		def norm: gsub("\r\n"; "\n") | gsub("^\\s+|\\s+$"; "");
		def is_fix: (.body // "") | norm | test("^/mill fix(\\s|$)");
		def mine: (.user.login // "") == $me;
		# marker_only: apart from blank and quoted lines, one "/mill fix" line with at most one word.
		def marker_only: [(.body // "") | norm | split("\n")[] | select(test("^\\s*(>|$)") | not)]
			| length == 1 and (.[0] | test("^\\s*/mill fix(\\s+\\S+)?\\s*$"));
		def quoted: [(.body // "") | norm | split("\n")[] | select(startswith(">"))
			| ltrimstr(">") | ltrimstr(" ")] | join("\n") | norm;
		def urls: [(.body // "") | scan("https?://[^\\s()<>\\[\\]\"'\''`]+")];
		($plus | split("\n")) as $plus
		| $review[0] as $review | $issue[0] as $issue
		| [$review[] | select(mine and is_fix) | .in_reply_to_id | select(. != null)] as $fixed
		| [$issue[] | select(mine and is_fix)] as $fixes
		| ([$review[] | select((mine and marker_only) | not)
			| . as $c
			| {id: "review-\(.id)", author: (.user.login // ""), created_at: (.created_at // ""),
			   url: (.html_url // "")}
			+ (if (($c.path // "") != "") then {path: $c.path} else {} end)
			+ (($c.line // $c.original_line) as $l | if $l != null then {line: $l} else {} end)
			+ {body: ($c.body // ""),
			   confirmed: (any($plus[]; . == "review-\($c.id)") or any($fixed[]; . == $c.id))}]
		 + [$issue[] | select((mine and marker_only) | not)
			| . as $c
			| ($c.body // "" | norm) as $cbody
			| {id: "issue-\(.id)", author: (.user.login // ""), created_at: (.created_at // ""),
			   url: (.html_url // ""), body: ($c.body // ""),
			   confirmed: (any($plus[]; . == "issue-\($c.id)")
				or any($fixes[]; .created_at > $c.created_at
					and (((($c.html_url // "") != "") and any(urls[]; . == $c.html_url))
						or (quoted as $q | $q != "" and $q == $cbody)
						or (((.body // "") | norm | split("\n")[0])
							| test("^/mill fix\\s+(issue-)?\($c.id)\\s*$")))))}])
		| sort_by(.created_at)
		| {schema: "mill/pr-comments@1", comments: .}' ||
		die "unexpected comments on pull request #$number"
	exit 0
fi

if [ "$event" = status ] || [ "$event" = base-status ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	owner=${repo%%/*}
	statuses=$(api_call GET "/repos/$repo/commits/$head_sha/status?per_page=100")
	runs=$(api_call GET "/repos/$repo/commits/$head_sha/check-runs?per_page=100")
	# A workflow run that failed without any job (a workflow file issue: invalid YAML or syntax)
	# has no check run. Candidates are the failed runs no check run points into; each is
	# confirmed by its jobs listing being empty.
	wfruns=$(api_call GET "/repos/$repo/actions/runs?head_sha=$head_sha&per_page=100")
	# On base-status, scheduled and manually dispatched workflow runs do not gate a PR: their
	# check runs and failed no-job runs are left out. A check run counts as theirs when its
	# details_url points into one of these listed runs.
	skip_runs="[]"
	if [ "$event" = base-status ]; then
		skip_runs=$(printf '%s' "$wfruns" | jq -c '[(.workflow_runs // [])[]
			| select(.event | IN("schedule", "workflow_dispatch")) | .id]') ||
			die "unexpected response listing the workflow runs of $head_sha"
	fi
	wf_candidates=$(printf '%s' "$wfruns" | jq -c --argjson runs "$runs" --argjson skip "$skip_runs" '
		[(.workflow_runs // [])[]
			| select(.id as $id | $skip | index($id) | not)
			| select(.status == "completed" and (.conclusion | IN("failure", "startup_failure")))
			| select(.id as $id | all(($runs.check_runs // [])[]; ((.details_url // "") | contains("/actions/runs/\($id)/")) | not))]') ||
		die "unexpected response listing the workflow runs of $head_sha"
	wf_failed="[]"
	for wf_id in $(printf '%s' "$wf_candidates" | jq -r '.[].id'); do
		wf_jobs=$(api_call GET "/repos/$repo/actions/runs/$wf_id/jobs?per_page=1")
		wf_failed=$(jq -nc --argjson acc "$wf_failed" --argjson cand "$wf_candidates" --argjson jobs "$wf_jobs" --argjson id "$wf_id" '
			if $jobs.total_count == 0 then $acc + [$cand[] | select(.id == $id)]
			elif ($jobs.total_count | type) == "number" then $acc
			else error("no total_count") end') ||
			die "unexpected response listing the jobs of workflow run $wf_id"
	done
	# A CI probe branch has no PR: report its head's state and print url "".
	ci_probe=$(field ci_probe)
	pr_url=""
	if [ "$event" = base-status ]; then
		ci_probe=""
	elif [ "$ci_probe" != true ] && [ -n "$branch" ]; then
		pr_url=$(find_pr_url "$branch")
	fi
	# The cancelled workflow runs of a PR head that can be re-run: those with a cancelled check
	# run, none of which was left without a runner. Each is {id, path, url, created, checks}.
	rerunnable="[]"
	if [ "$event" = status ] && [ "$ci_probe" != true ]; then
		rerunnable=$(printf '%s' "$wfruns" | jq -c --argjson runs "$runs" '
			[(.workflow_runs // [])[]
				| select(.status == "completed" and .conclusion == "cancelled")
				| . as $w
				| {id: $w.id, path: ($w.path // $w.name // "workflow"), url: ($w.html_url // ""),
				   created: ($w.created_at // ""),
				   checks: [($runs.check_runs // [])[]
					| select(.status == "completed" and .conclusion == "cancelled" and .id != null)
					| select(((.check_suite.id // null) != null and .check_suite.id == $w.check_suite_id)
						or ((.details_url // "") | contains("/actions/runs/\($w.id)/")))
					| .id]}
				| select(.checks | length > 0)]') ||
			die "unexpected response listing the workflow runs of $head_sha"
		printf '%s' "$rerunnable" | jq -r '.[] | .id as $run | .checks[] | "\($run) \(.)"' >"$tmp/rerunnable" ||
			die "cannot list the cancelled check runs of $head_sha"
		while read -r run_id cid; do
			answer=$(no_runner "$cid") || exit 1
			if [ "$answer" = true ]; then
				rerunnable=$(printf '%s' "$rerunnable" | jq -c --argjson id "$run_id" 'map(select(.id != $id))') ||
					die "cannot list the cancelled workflow runs of $head_sha"
			fi
		done <"$tmp/rerunnable"
	fi
	# The forge's own view of the open PR: its draft flag and whether it merges cleanly.
	pr_draft=""
	pr_mergeable=""
	if [ "$event" != base-status ] && [ -n "$pr_url" ]; then
		number=$(find_pr "$branch")
		[ -n "$number" ] || die "pull request $pr_url vanished while reading its state"
		payload=$(jq -n --arg owner "$owner" --arg name "${repo#*/}" --argjson n "$number" '{
			query: "query($owner: String!, $name: String!, $n: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $n) { isDraft mergeable } } }",
			variables: {owner: $owner, name: $name, n: $n}}') || die "cannot build the pull request query"
		resp=$(graphql "$payload") || exit 1
		errors=$(printf '%s' "$resp" | jq -r '(.errors // []) | map(.message // tostring) | join("; ")') ||
			die "unexpected response reading pull request #$number"
		[ -z "$errors" ] || die "reading pull request #$number failed: $errors: give the token Pull requests: Read on $repo"
		pr_draft=$(printf '%s' "$resp" | jq -r '.data.repository.pullRequest.isDraft | if type == "boolean" then tostring else error("no isDraft") end') ||
			die "unexpected response reading pull request #$number: no isDraft"
		pr_mergeable=$(printf '%s' "$resp" | jq -r '.data.repository.pullRequest.mergeable
			| if . == "MERGEABLE" then "mergeable" elif . == "CONFLICTING" then "conflicting" else "unknown" end') ||
			die "unexpected response reading pull request #$number"
	fi
	jq -n --argjson statuses "$statuses" --argjson runs "$runs" --argjson wfruns "$wfruns" --argjson wf "$wf_failed" --argjson skip "$skip_runs" --argjson rerunnable "$rerunnable" --arg url "$pr_url" --arg probe "$ci_probe" \
		--arg draft "$pr_draft" --arg mergeable "$pr_mergeable" '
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
		def run_state:
			if .status != "completed" then "pending"
			elif .conclusion == "cancelled" then "pending"
			elif (.conclusion | IN("failure", "timed_out", "action_required", "startup_failure")) then "failure"
			else "success" end;
		# superseded: the check run belongs to a workflow run (matched by check_suite.id) of which a
		# newer run (by created_at, then id) of the same workflow exists for the head SHA.
		def superseded:
			(.check_suite.id // null) as $suite
			| ($wfruns.workflow_runs // []) as $wruns
			| ($suite != null) and any($wruns[] | select(.check_suite_id == $suite and .workflow_id != null); . as $w
				| any($wruns[]; .workflow_id == $w.workflow_id
					and [(.created_at // ""), (.id // 0)] > [($w.created_at // ""), ($w.id // 0)]));
		# unexpanded: completed runs named "<name> (...)" exist, the legs of this matrix job.
		def unexpanded($all):
			(.name // "") as $n
			| ($n != "") and any($all[]; .status == "completed"
				and ((.name // "") | startswith($n + " (") and endswith(")")));
		# The statuses mill posts itself are not CI: they never count as checks.
		([($statuses.statuses // [])[]
			| select((.context // "") | startswith("mill/") | not)
			| {name: .context, url: (.target_url // ""), state: (.state | status_state)}]
		 + [($runs.check_runs // [])
			| map(select(([(.details_url // "") | capture("/actions/runs/(?<r>[0-9]+)/") | .r | tonumber] | .[0]) as $r
				| $r == null or ($skip | index($r) | not))) as $all
			# Only the newest run of each check counts: by started_at, then id, then position.
			| def newest_key: [(.value.started_at // ""), (.value.id // 0), .key];
			  ($all | to_entries) as $entries
			| $entries[] | . as $e
			| select(all($entries[]; .value.name != $e.value.name or (newest_key <= ($e | newest_key))))
			| .value
			# A cancelled job of a re-runnable run: its run is listed once, below.
			| select(.id as $id | .conclusion != "cancelled" or all($rerunnable[].checks[]; . != $id))
			| run_state as $s
			| {name: .name, url: (.html_url // ""), state: $s}
			# A cancelled run: its id, to read its annotations below.
			+ (if .conclusion == "cancelled" and .status == "completed" and .id != null then {_cid: .id} else {} end)
			# A cancelled run that is superseded or replaced by matrix legs: dropped below unless
			# its annotations say no runner picked it up.
			+ (if .conclusion == "cancelled" and .status == "completed" and (superseded or unexpanded($all)) then {_drop: true} else {} end)
			+ (if $s == "failure" then {summary: (((.output.title // "") + "\n" + (.output.summary // "")) | cut(2048))} else {} end)
			# A failing GitHub Actions job: its job id, for the log fetch below.
			+ (if $s == "failure" then
				([(.details_url // "") | capture("/actions/runs/[0-9]+/job/(?<job>[0-9]+)")][0].job // null) as $job
				| if $job != null then {_job: $job} else {} end
			  else {} end)]
		 # One check per workflow of a re-runnable run, for its newest such run. It is marked only
		 # when no run of the head is active: a re-run could cancel that one (concurrency group).
		 + [$rerunnable | group_by(.path)[] | max_by([.created, .id])
			| {name: .path, url: .url, state: "pending"}
			+ (if all(($wfruns.workflow_runs // [])[]; .status == "completed") then {cancelled: "run"} else {} end)]
		 + [$wf[] | (.path // .name // "workflow") as $p
			| {name: $p, url: (.html_url // ""), state: "failure",
			   summary: "the workflow run failed without any job: \($p) likely has a workflow file issue (invalid YAML or workflow syntax); run actionlint on it"}]
		) as $checks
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
		die "unexpected response reading the statuses and check runs of $head_sha"
	# The failing log lines of each failing Actions job: the lines around each failure its log
	# names, else its last 60 lines, cut to 4096 bytes on a line boundary. A log that cannot be
	# fetched is left out with a warning.
	# A cancelled check whose annotation says no runner picked its job up gets "cancelled":
	# "no-runner"; any other cancelled job check (a newer push, a concurrency group) gets no field.
	jq -r '.checks | to_entries[] | select(.value._cid != null) | "\(.key) \(.value._cid)"' \
		"$tmp/status.json" >"$tmp/cancelled" || die "cannot list the cancelled check runs of $head_sha"
	while read -r index cid; do
		answer=$(no_runner "$cid") || exit 1
		if [ "$answer" = true ]; then
			jq --argjson i "$index" '.checks[$i].cancelled = "no-runner"' "$tmp/status.json" >"$tmp/status.next" ||
				die "cannot update the status document"
			mv "$tmp/status.next" "$tmp/status.json" || die "cannot update the status document"
		fi
	done <"$tmp/cancelled"
	# A superseded or matrix-replaced cancelled check without the no-runner mark is left out.
	jq 'del(.checks[] | select(._drop == true and .cancelled == null)) | del(.checks[]._drop)
		| .checks as $checks
		| .state = (if any($checks[]; .state == "failure") then "failure"
			elif any($checks[]; .state == "pending") then "pending"
			elif ($checks | length) > 0 then "success"
			else "none" end)' "$tmp/status.json" >"$tmp/status.next" ||
		die "cannot update the status document"
	mv "$tmp/status.next" "$tmp/status.json" || die "cannot update the status document"
	jq -r '.checks | to_entries[] | select(.value._job != null) | "\(.key) \(.value._job)"' \
		"$tmp/status.json" >"$tmp/jobs" || die "cannot list the failing jobs of $head_sha"
	while read -r index job; do
		if fetch_job_log "$job" && jq -Rs --argjson i "$index" --slurpfile doc "$tmp/status.json" '
			# cut_lines: the first lines of the input array that fit in 4096 bytes.
			def cut_lines:
				reduce .[] as $line ({len: 0, out: [], full: false};
					if .full then .
					else ($line | utf8bytelength + 1) as $w
						| if .len + $w > 4096 then .full = true else .len += $w | .out += [$line] end
					end)
				| .out;
			# w: the bytes line $i takes in the excerpt, with its newline.
			def w($lines; $i): ($lines[$i] | utf8bytelength) + 1;
			def names_failure: contains("--- FAIL") or contains("panic:") or contains("FAIL\t") or contains("##[error]");
				# sgr: a line without ANSI SGR colour escapes (ESC [ digits and semicolons m).
				def sgr: gsub("\u001b\\[[0-9;]*m"; "");
				def stripts: sub("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z "; "") | sgr;
				(split("\n") | if .[-1] == "" then .[:-1] else . end | map(sgr)) as $lines
				| ($lines | map(stripts)) as $t
				| ($lines | length) as $n
				# gotestsum: each "=== FAIL: <pkg> <Test>" line up to the next "=== ", DONE or FAIL<tab> line.
				| [range($n) | select($t[.] | test("^=== FAIL: ")) | . as $s
					| (first(range($s + 1; $n) | select($t[.] | test("^(=== |DONE |FAIL\t)"))) // $n) as $e0
					| ([range($s + 1; $e0) | select($t[.] | test("^\\s*$") | not)] | (.[-1] // $s) + 1) as $e
					| {from: $s, to: $e,
						start: (first(range($s + 1; $e) | select($t[.] | test("_test\\.go:[0-9]+:"))) // $s), names: [$s]}] as $gblocks
				# plain go test: from the first _test.go:N: line after "=== RUN <Test>" through "--- FAIL: <Test>".
				| [range($n) | select($t[.] | test("^\\s*--- FAIL: \\S+")) | . as $j
					| ($t[$j] | capture("^\\s*--- FAIL: (?<name>\\S+)").name) as $name
					| (first(range($j - 1; -1; -1) | select($t[.] | test("^=== RUN\\s+") and (sub("^=== RUN\\s+"; "") == $name))) // null) as $r
					| select($r != null)
					| (first(range($r + 1; $j) | select($t[.] | test("_test\\.go:[0-9]+:"))) // null) as $f
					| select($f != null)
					| {from: $f, to: ($j + 1), start: $f, names: [$j]}] as $pblocks
				| ([$gblocks[], $pblocks[]] | sort_by(.from)
					| reduce .[] as $b ([]; if length > 0 and $b.from < .[-1].to then .[-1].to = ([.[-1].to, $b.to] | max) | .[-1].names += $b.names else . + [$b] end)
					| map(. + {head: ([.to - .from, .start - .from + 5] | min)})) as $blocks
				| (reduce ($blocks[] | range(.from; .to)) as $i ({}; .[$i | tostring] = true)) as $cov
				| [range($n) | select(($cov[tostring] | not) and ($lines[.] | names_failure))] as $hits
				# windows: 15 lines before and 5 after each failure line outside a block, merged, minus block lines.
				| ([foreach $hits[] as $hit ({next: 0};
						.next as $prev
						| .from = ([$prev, $hit - 15] | max)
						| .next = ([$hit + 6, $n] | min);
						{from: .from, to: .next})]
					| reduce .[] as $w ([]; if length > 0 and $w.from <= .[-1].to then .[-1].to = $w.to else . + [$w] end)
					| [.[] | (reduce range(.from; .to) as $i ([];
							if $cov[$i | tostring] then .
							elif length > 0 and .[-1].to == $i then .[-1].to = $i + 1
							else . + [{from: $i, to: ($i + 1), head: 0}] end))[]]) as $windows
				| ([$blocks[], $windows[]] | sort_by(.from)) as $items
				| (if ($items | length) > 0 then
						# Lines are kept as a set of indexes; the cost is their bytes with newlines plus 4 for
						# each "..." line between two runs of kept lines.
						def sadd($i): ($i | tostring) as $k
							| if .sel[$k] then .
								else .sel[$k] = true | .bytes += w($lines; $i)
									| .runs += 1 - (if .sel[($i - 1 | tostring)] then 1 else 0 end) - (if .sel[($i + 1 | tostring)] then 1 else 0 end)
								end;
						def scost: .bytes + 4 * ([.runs - 1, 0] | max);
						# 1. The line that names each failing test and the "FAIL<tab><pkg>" lines that name its
						# package, in log order, while they fit.
						(reduce (([$items[] | (.names // [])[]] + [range($n) | select(($cov[tostring] | not) and ($t[.] | test("^FAIL\t")))]) | sort[]) as $i ({sel: {}, bytes: 0, runs: 0, full: false};
							if .full then .
							else sadd($i) as $n | if ($n | scost) > 4096 then .full = true else $n end end)
						# 2. The head of each block (its start line and what follows), whole or not at all.
						| .full = false
						| reduce $items[] as $it (.;
							if $it.head == 0 or .full then .
							else (reduce range($it.from; $it.from + $it.head) as $i (.; sadd($i))) as $n
								| if ($n | scost) > 4096 then .full = true else $n end
							end)
						# 3. The rest of each item in log order.
						| .full = false
						| reduce $items[] as $it (.;
							reduce range($it.from; $it.to) as $i (.;
								if .full then .
								else sadd($i) as $n | if ($n | scost) > 4096 then .full = true else $n end end))
						| [.sel | keys[] | tonumber] | sort) as $keep
						| (reduce $keep[] as $i ({out: [], prev: null};
							.out += (if .prev != null and $i != .prev + 1 then ["...", $lines[$i]] else [$lines[$i]] end)
							| .prev = $i) | .out)
					else $lines[-60:] | reverse | cut_lines | reverse end
					| join("\n")) as $log
			| $doc[0] | if $log != "" then .checks[$i].log = $log else . end' \
			"$tmp/joblog" >"$tmp/status.next"; then
			mv "$tmp/status.next" "$tmp/status.json" || die "cannot update the status document"
		else
			echo "github hook: warning: could not read the log of job $job; the check is reported without its log lines" >&2
		fi
	done <"$tmp/jobs"
	if [ "$event" = base-status ]; then
		# No PR: url is the workflow run of the first failing check, else of any check.
		jq 'def run_url: ((.url // "") | capture("^(?<r>.*/actions/runs/[0-9]+)").r) // (.url // "");
			(([.checks[] | select(.state == "failure")] + .checks)[0] // null) as $c
			| del(.checks[]._job, .checks[]._cid) + {url: (if $c == null then "" else ($c | run_url) end)}' \
			"$tmp/status.json" || die "cannot print the status document"
		exit 0
	fi
	jq 'del(.checks[]._job, .checks[]._cid)' "$tmp/status.json" || die "cannot print the status document"
	exit 0
fi

if [ "$event" = ready ]; then
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$branch" ] || die "review_branch missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	owner=${repo%%/*}
	number=$(find_pr "$branch")
	[ -n "$number" ] || die "no open pull request from $branch to mark ready for review: publish the task first"
	pr=$(api_call GET "/repos/$repo/pulls/$number")
	draft=$(printf '%s' "$pr" | jq -r '.draft == true') || die "unexpected response reading pull request #$number"
	pr_url=$(printf '%s' "$pr" | jq -r '.html_url // empty') || die "unexpected response reading pull request #$number"
	if [ "$draft" = true ]; then
		node_id=$(printf '%s' "$pr" | jq -r '.node_id // empty') || die "unexpected response reading pull request #$number"
		[ -n "$node_id" ] || die "GET /repos/$repo/pulls/$number did not name the pull request's node_id"
		payload=$(jq -n --arg id "$node_id" '{
			query: "mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }",
			variables: {id: $id}}') || die "cannot build the markPullRequestReadyForReview request"
		resp=$(graphql "$payload") || exit 1
		# GraphQL reports a refused mutation as errors in a 200 answer.
		errors=$(printf '%s' "$resp" | jq -r '(.errors // []) | map(.message // tostring) | join("; ")') ||
			die "unexpected response marking pull request #$number ready for review"
		[ -z "$errors" ] || die "marking pull request #$number ready for review failed: $errors: give the token Pull requests: Read and write on $repo"
	fi
	[ -z "$pr_url" ] || printf '%s\n' "$pr_url"
	exit 0
fi

if [ "$event" = stale ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	# A refused status only warns, as on update.
	api_request POST "/repos/$repo/statuses/$head_sha" \
		'{"state":"failure","context":"mill/merge-order","description":"stale base: wait for mill to re-publish"}'
	case $status in
	2??) ;;
	*)
		msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		echo "github hook: warning: could not set the mill/merge-order status on $head_sha (HTTP $status: $msg): give the token Commit statuses: Read and write on $repo" >&2
		;;
	esac
	exit 0
fi

if [ "$event" = rerun ]; then
	head_sha=$(field head_sha)
	[ -n "$remote_url" ] || die "remote_url missing from the hook input"
	[ -n "$head_sha" ] || die "head_sha missing from the hook input"
	repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
	owner=${repo%%/*}
	api_request GET "/repos/$repo/actions/runs?head_sha=$head_sha&per_page=100"
	case $status in
	2??) ;;
	403) die "re-running CI failed: give the token Actions: Read and write on $repo" ;;
	*)
		msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		die "GET $url failed: HTTP $status: $msg"
		;;
	esac
	jq -r --arg sha "$head_sha" '(.workflow_runs // [])[]
		| select(.head_sha == $sha and (.conclusion == "failure" or .conclusion == "cancelled"))
		| "\(.id) \(.conclusion)"' "$out" >"$tmp/failed_runs" ||
		die "unexpected response listing the workflow runs of $head_sha"
	[ -s "$tmp/failed_runs" ] ||
		die "no failed or cancelled workflow run for $head_sha in $repo: nothing to re-run; wait for CI to finish or check its runs on GitHub"
	while read -r run_id conclusion; do
		# A cancelled run is re-run whole: its jobs may not have failed, or not even been expanded.
		action=rerun-failed-jobs
		what="the failed jobs of workflow run $run_id"
		if [ "$conclusion" = cancelled ]; then
			action=rerun
			what="cancelled workflow run $run_id"
		fi
		api_request POST "/repos/$repo/actions/runs/$run_id/$action"
		case $status in
		2??) ;;
		403) die "re-running CI failed: give the token Actions: Read and write on $repo" ;;
		*)
			msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
			[ -n "$msg" ] || msg=$(cat "$out")
			die "re-running $what failed: POST $url: HTTP $status: $msg"
			;;
		esac
	done <"$tmp/failed_runs"
	if [ -n "$branch" ]; then
		pr_url=$(find_pr_url "$branch")
		[ -z "$pr_url" ] || printf '%s\n' "$pr_url"
	fi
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
repo=$(repo_from_url "$remote_url") || die "cannot parse owner/repo from remote URL $remote_url"
owner=${repo%%/*}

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
		stacked="Stacked on #$parent: merge that first"
	else
		stacked="Stacked on $parent_branch"
	fi
	body=$(printf '%s\n\n%s' "$stacked" "$description")
fi
if [ -n "$merge_first" ]; then
	checklist=$(printf '%s\n' "$merge_first" | jq -rs '"## Merge first\n\n"
		+ (map("- [\(if .landed then "x" else " " end)] Merge \(.label) (\(.task_id)) first") | join("\n"))') ||
		die "cannot build the Merge first checklist"
	body=$(printf '%s\n\n%s' "$body" "$checklist")
fi

draft=true
if [ "${MILL_GITHUB_DRAFT:-}" = 0 ]; then
	draft=false
fi

number=$(find_pr "$branch")
if [ -z "$number" ] && [ "$event" = update ]; then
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
if [ -n "$number" ] && [ -n "$merge_first" ] && [ "$event" = update ]; then
	# Keep the PR body as it is (the operator may have edited it) and only tick the Merge
	# first items that landed; never untick one.
	pr=$(api_call GET "/repos/$repo/pulls/$number")
	old_body=$(printf '%s' "$pr" | jq -r '.body // ""') || die "unexpected response reading pull request #$number"
	new_body=$(printf '%s\n' "$merge_first" | jq -rs --arg body "$old_body" '
		[.[] | select(.landed) | "- [ ] Merge \(.label) (\(.task_id)) first"] as $landed
		| $body | split("\n")
		| map((rtrimstr("\r")) as $line
			| if ($landed | index([$line])) != null then "- [x] " + ltrimstr("- [ ] ") else . end)
		| join("\n")') || die "cannot tick the Merge first checklist of pull request #$number"
	if [ "$new_body" != "$old_body" ]; then
		payload=$(jq -n --arg base "$base" --arg title "$title" --arg body "$new_body" \
			'{base: $base, title: $title, body: $body}')
	else
		payload=$(jq -n --arg base "$base" --arg title "$title" '{base: $base, title: $title}')
	fi
	resp=$(api_call PATCH "/repos/$repo/pulls/$number" "$payload")
elif [ -n "$number" ]; then
	payload=$(jq -n --arg base "$base" --arg title "$title" --arg body "$body" \
		'{base: $base, title: $title, body: $body}')
	resp=$(api_call PATCH "/repos/$repo/pulls/$number" "$payload")
else
	payload=$(jq -n --arg head "$branch" --arg base "$base" --arg title "$title" --arg body "$body" \
		--argjson draft "$draft" \
		'{head: $head, base: $base, title: $title, body: $body, draft: $draft}')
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
	*)
		msg=$(jq -r '.message // empty' "$out" 2>/dev/null) || msg=""
		[ -n "$msg" ] || msg=$(cat "$out")
		echo "github hook: warning: could not set the mill/merge-order status on $head_sha (HTTP $status: $msg): give the token Commit statuses: Read and write on $repo" >&2
		;;
	esac
fi
printf '%s' "$resp" | jq -r '.html_url // empty'
