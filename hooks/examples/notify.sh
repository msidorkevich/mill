#!/bin/sh
# Example mill on_event hook: reports a task that was blocked, failed, verified or landed, and
# anything that needs you, as one line. POSIX sh; needs only jq, and curl to post.
#
# Input: the mill/hook@1 JSON document on stdin.
# Environment:
#   MILL_NOTIFY_URL   webhook URL; the line is POSTed as {"text": line} (Slack-compatible
#                     incoming webhook). List it in hook_env.
#   MILL_NOTIFY_FILE  file the line is appended to, when MILL_NOTIFY_URL is not set. List it
#                     in hook_env.
#   MILL_HOOK_EVENT   the event (blocked, failed, verified, landed, needs_you); overrides the
#                     document's event
#   MILL_HOOK_CHECK   when 1, check that jq (and curl when MILL_NOTIFY_URL is set) is
#                     installed and exit (mill doctor)
#
# The line is
#   mill: <event> <goal>/<task>: <title> (<status>: <reason>)
# for a task, or for needs_you
#   mill: needs you: <item.text> -> <item.command>
set -eu

die() {
	printf 'notify hook: %s\n' "$*" >&2
	exit 1
}

if [ "${MILL_HOOK_CHECK:-}" = 1 ]; then
	command -v jq >/dev/null 2>&1 || die "jq not found: install jq"
	if [ -n "${MILL_NOTIFY_URL:-}" ]; then
		command -v curl >/dev/null 2>&1 || die "curl not found: install curl"
	fi
	exit 0
fi

if [ -z "${MILL_NOTIFY_URL:-}" ] && [ -z "${MILL_NOTIFY_FILE:-}" ]; then
	die "nowhere to send the notification: set MILL_NOTIFY_URL (a webhook) or MILL_NOTIFY_FILE (a file to append to), and list it in hook_env"
fi

doc=$(cat) || die "cannot read the hook document on stdin"
line=$(printf '%s' "$doc" | jq -r --arg event "${MILL_HOOK_EVENT:-}" '
	def one: tostring | gsub("[\r\n\t]+"; " ");
	(if $event != "" then $event else (.event // "") end) as $ev
	| if $ev == "needs_you" then
		"mill: needs you: " + ((.item.text // "") | one)
		+ (if (.item.command // "") != "" then " -> " + (.item.command | one) else "" end)
	else
		"mill: " + $ev + " "
		+ (if (.task_id // "") != "" then .task_id else (.goal_id // "") end)
		+ (if (.title // "") != "" then ": " + (.title | one) else "" end)
		+ (if (.status // "") != "" then
			" (" + .status + (if (.reason // "") != "" then ": " + (.reason | one) else "" end) + ")"
		else "" end)
	end') || die "stdin is not a mill/hook@1 JSON document"

if [ -n "${MILL_NOTIFY_URL:-}" ]; then
	jq -n --arg text "$line" '{text: $text}' |
		curl -fsS -X POST -H 'Content-Type: application/json' --data-binary @- "$MILL_NOTIFY_URL" >/dev/null ||
		die "POST to MILL_NOTIFY_URL failed; check the URL and that the webhook accepts {\"text\": ...}"
else
	printf '%s\n' "$line" >>"$MILL_NOTIFY_FILE" || die "cannot append to $MILL_NOTIFY_FILE; check the path and its permissions"
fi
