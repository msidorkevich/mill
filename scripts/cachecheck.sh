#!/bin/sh
# cachecheck.sh: check that `go test` results are reused in a fresh checkout of HEAD.
#
# Run from the repository root (usually through `make`). The script warms the Go test cache
# in the checkout, then runs the same command in a temporary detached worktree of HEAD. Every
# package that reran there, and is not listed in scripts/cachecheck-allowed.txt, is a test
# that reads something outside the cache key: its own path, a file's modification time, an
# environment variable. The script prints each cached package, then each rerun package with the
# reason it found.
#
# Environment: TOUCH=1 gives every tracked file of the worktree an old modification time
# first, which finds tests that depend on file times. PKGS limits the packages both runs test
# (space-separated `go test` package patterns, default ./...), e.g.
# PKGS="./internal/config ./internal/doctor".
#
# Both runs must use identical flags and environment. Go puts -json, -timeout and GODEBUG
# into the test cache key, so any difference between the two runs makes every package miss.

set -u

LC_ALL=C
export LC_ALL

me=cachecheck
script_dir=$(dirname "$0")
allowed_file=$script_dir/cachecheck-allowed.txt

# Flags shared by every go run. Keep them in one place: see the note above.
GODEBUG=gocachetest=1,gocachehash=1
GOFLAGS="${GOFLAGS:+$GOFLAGS }-trimpath"
export GODEBUG GOFLAGS
test_flags='-json -timeout=20m'

# Keep TOUCH out of the tests: those of this script run it themselves and would inherit it.
touch=${TOUCH:-}
unset TOUCH
# Likewise PKGS, which the tests must not see either.
pkgs=${PKGS:-./...}
unset PKGS

# gocachehash output is very large; keep only the lines needed while it streams.
keep='^(testcache:|HASH\[testInputs\])'

tmp=
wt=
gopid=
fpid=

say() { echo "$me: $*" >&2; }
fail() { say "$*"; exit 1; }

cleanup() {
	rc=$?
	trap - EXIT INT TERM
	for p in $gopid $fpid; do
		kill "$p" 2>/dev/null # already gone is fine
	done
	if [ -n "$wt" ] && [ -e "$wt" ]; then
		if ! git worktree remove --force "$wt" >/dev/null 2>&1; then
			say "could not remove worktree $wt: run 'git worktree remove --force $wt' and delete $tmp"
			rc=1
		fi
	fi
	if [ -n "$tmp" ] && [ -e "$tmp" ]; then
		if ! rm -rf "$tmp"; then
			say "could not remove $tmp: delete it by hand"
			rc=1
		fi
	fi
	git worktree prune 2>/dev/null # drop metadata of a worktree that never got created
	exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

root=$(git rev-parse --show-toplevel) || fail "not inside a git repository: run it from the mill repository root"
cd "$root" || fail "cannot enter $root"
root=$(pwd -P)

# The allowed list: non-comment, non-empty lines. It may name no package: then every rerun fails.
[ -f "$allowed_file" ] || fail "allowed list $allowed_file is missing: create it with one package import path per line, or only comments to allow none"
allowed=$(sed -e 's/#.*//' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' "$allowed_file") ||
	fail "cannot read the allowed list $allowed_file: check its permissions"
allowed=$(printf '%s\n' "$allowed" | grep -v '^$')

if [ -n "$(git status --porcelain)" ]; then
	say "warning: the checkout has uncommitted changes; the worktree holds HEAD only, so they are not tested"
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/cachecheck.XXXXXX") || fail "cannot create a temporary directory: check TMPDIR"
tmp=$(cd "$tmp" && pwd -P)
wt=$tmp/tree
git worktree add --detach "$wt" HEAD >/dev/null 2>&1 || {
	wt=
	fail "cannot create a worktree of HEAD: does the repository have a commit?"
}

if [ "$touch" = 1 ]; then
	git -C "$wt" ls-files | while IFS= read -r f; do
		touch -h -t 200001010000 "$wt/$f" || exit 1
	done || fail "cannot change modification times in $wt"
fi

# run_go DIR STDOUT STDERR ARGS...: run `go test $test_flags ARGS` in DIR. Stdout goes to
# STDOUT; stderr is filtered to the needed lines into STDERR while it streams.
run_go() {
	rg_dir=$1 rg_out=$2 rg_err=$3
	shift 3
	rm -f "$tmp/fifo"
	mkfifo "$tmp/fifo" || return 1
	grep -E "$keep" <"$tmp/fifo" >"$rg_err" &
	fpid=$!
	# shellcheck disable=SC2086
	(cd "$rg_dir" && exec go test $test_flags "$@") >"$rg_out" 2>"$tmp/fifo" &
	gopid=$!
	wait "$gopid"
	rg_rc=$?
	wait "$fpid"
	gopid=
	fpid=
	rm -f "$tmp/fifo"
	return "$rg_rc"
}

echo "$me: warming the cache in $root" >&2
# shellcheck disable=SC2086 # PKGS is a space-separated list of patterns
run_go "$root" "$tmp/warm.json" "$tmp/warm.err" $pkgs ||
	fail "go test failed in the checkout (warm run); fix the failing tests, then run it again"

echo "$me: running the same command in a worktree of HEAD" >&2
# shellcheck disable=SC2086
run_go "$wt" "$tmp/tree.json" "$tmp/tree.err" $pkgs ||
	fail "go test failed in the worktree of HEAD; fix the failing tests (the worktree holds committed files only), then run it again"

# Packages with a package-level pass or fail event and no (cached) output line.
awk '
{
	if (!match($0, /"Action":"[a-z]+"/)) next
	a = substr($0, RSTART + 10, RLENGTH - 11)
	if (!match($0, /"Package":"[^"]*"/)) next
	p = substr($0, RSTART + 11, RLENGTH - 12)
	if ($0 ~ /"Test":/) next
	if (a == "pass" || a == "fail") seen[p] = 1
	if (a == "output" && index($0, "(cached)")) cached[p] = 1
}
END { for (p in seen) { n++; if (p in cached) print p > hit; else print p > out } print n + 0 }
' out="$tmp/rerun.unsorted" hit="$tmp/cached.unsorted" "$tmp/tree.json" >"$tmp/count.txt"
touch "$tmp/rerun.unsorted" "$tmp/cached.unsorted"
sort "$tmp/rerun.unsorted" >"$tmp/rerun.txt"
sort "$tmp/cached.unsorted" >"$tmp/cached.txt"
if [ "$(cat "$tmp/count.txt")" = 0 ]; then
	fail "the second run reported no packages: go test -json printed no package results; check that 'go test $pkgs' works here"
fi

# esc ROOT: escape ROOT for use in a sed pattern.
esc() { printf '%s\n' "$1" | sed 's/[][\.*^$|]/\\&/g'; }

# inputs FILE ROOT: the HASH[testInputs] lines of FILE, unquoted, with ROOT replaced by ".".
inputs() {
	grep '^HASH\[testInputs\]' "$1" |
		sed -e 's/^HASH\[testInputs\]: *//' -e 's/^"//' -e 's/\\n"$//' -e "s|$(esc "$2")|.|g"
}

# explain PKG: print why PKG reran, by comparing its test inputs in both trees. The package's
# result is cached by now, so the rerun for the single package is quick.
explain() {
	ex_pkg=$1
	ex_key=$(printf '%s' "$ex_pkg" | tr -c 'A-Za-z0-9' '_')
	if ! run_go "$root" "$tmp/one.json" "$tmp/one-checkout-$ex_key.err" "$ex_pkg" ||
		! run_go "$wt" "$tmp/one.json" "$tmp/one-tree-$ex_key.err" "$ex_pkg"; then
		echo "  reason: not found, the single-package rerun failed"
		return
	fi
	inputs "$tmp/one-checkout-$ex_key.err" "$root" >"$tmp/a.txt"
	inputs "$tmp/one-tree-$ex_key.err" "$wt" >"$tmp/b.txt"
	found=
	diff "$tmp/a.txt" "$tmp/b.txt" | sed -n -e 's/^< /checkout: /p' -e 's/^> /worktree: /p' >"$tmp/diff.txt"
	if [ -s "$tmp/diff.txt" ]; then
		found=1
		echo "  reason: a test input changed:"
		head -n 20 "$tmp/diff.txt" | sed 's/^/    /'
	fi
	# Go hashes the absolute path, so any in-module path is itself a cause.
	grep -F "$wt" "$tmp/one-tree-$ex_key.err" | grep '^HASH\[testInputs\]' |
		sed -e 's/^HASH\[testInputs\]: *//' -e 's/^"//' -e 's/\\n"$//' -e "s|$(esc "$wt")|.|g" >"$tmp/paths.txt"
	if [ -s "$tmp/paths.txt" ]; then
		found=1
		echo "  reason: the test reads in-module paths, which Go hashes as absolute paths:"
		head -n 20 "$tmp/paths.txt" | sed 's/^/    /'
	fi
	if [ -z "$found" ]; then
		echo "  reason: not found; no test input differs between the trees (see the testcache: lines of a run with GODEBUG=gocachetest=1)"
	fi
}

# Name every package that hit the cache, so a package's result can be looked up in the output.
sed 's/^/cached: /' "$tmp/cached.txt"
echo "$me: $(wc -l <"$tmp/cached.txt" | tr -d ' ') of $(cat "$tmp/count.txt") packages cached in the worktree" >&2

bad=
while IFS= read -r pkg; do
	if printf '%s\n' "$allowed" | grep -Fxq -- "$pkg"; then
		echo "rerun (allowed): $pkg"
	else
		echo "rerun (NOT allowed): $pkg"
		bad="$bad $pkg"
	fi
	explain "$pkg"
done <"$tmp/rerun.txt"

if [ -n "$bad" ]; then
	fail "packages reran in a fresh worktree of HEAD and are not allowed:$bad. Fix each test so its result can be cached (see the reasons above), or add the package to $allowed_file if it must always run"
fi
echo "$me: ok, only allowed packages reran"
exit 0
