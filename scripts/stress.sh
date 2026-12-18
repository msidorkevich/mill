#!/bin/sh
# Repeats tests while busy loops overload the CPUs, to expose tests whose outcome depends on how
# fast the machine is. `make stress` runs it. Settings, from the environment:
#   TESTS    go test -run regexp (default: all tests)
#   PKGS     space-separated packages (default: ./...)
#   COUNT    how often each test runs (default: 3)
#   BURNERS  number of busy loops (default: 4 per CPU)
# It exits with go test's status.

fail() {
	echo "stress: $*" >&2
	exit 1
}

TESTS=${TESTS-}
PKGS=${PKGS:-./...}
COUNT=${COUNT:-3}
if [ -z "${BURNERS-}" ]; then
	cpus=$(getconf _NPROCESSORS_ONLN) || cpus=
	case $cpus in
	'' | *[!0-9]*) fail "cannot read the number of CPUs (getconf _NPROCESSORS_ONLN); set BURNERS to the number of busy loops to start" ;;
	esac
	BURNERS=$((cpus * 4))
fi
case $BURNERS in
*[!0-9]*) fail "BURNERS=$BURNERS is not a number; set it to the number of busy loops to start" ;;
esac
[ "$BURNERS" -gt 0 ] || fail "BURNERS=$BURNERS starts no busy loop; set it to 1 or more"

# PKGS is split at spaces; no file name expansion.
set -f

# A run that tests nothing passes in go test, so check that TESTS matches something. -list takes
# no subtest pattern: only the part before the first / selects top-level tests. -run runs no
# benchmarks, so a benchmark is no match.
if [ -n "$TESTS" ]; then
	listing=$(go test -list "${TESTS%%/*}" $PKGS) || {
		printf '%s\n' "$listing" >&2
		fail "go test -list failed; fix the error above (TESTS=$TESTS, PKGS=$PKGS)"
	}
	found=
	while IFS= read -r line; do
		case $line in
		Test* | Example* | Fuzz*) found=1 ;;
		esac
	done <<END
$listing
END
	[ -n "$found" ] || fail "no test in $PKGS matches TESTS=$TESTS; fix TESTS or PKGS"
fi

burners=
gotest=

# Runs on every exit and keeps the exit status. Burners hold no state, so they get SIGKILL, which
# also reaches one that has not finished starting.
cleanup() {
	status=$?
	trap '' INT TERM HUP
	[ -z "$gotest" ] || kill "$gotest" 2>/dev/null
	if [ -n "$burners" ]; then
		kill -KILL $burners 2>/dev/null
		# The shell reports each killed job on stderr.
		wait $burners 2>/dev/null
	fi
	exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# A busy loop that ends when the process $1 is gone, so that even SIGKILL of the script leaves
# none behind.
burn() {
	while kill -0 "$1" 2>/dev/null; do
		i=0
		while [ "$i" -lt 10000 ]; do
			i=$((i + 1))
		done
	done
}

echo "stress: starting $BURNERS busy loops"
n=0
while [ "$n" -lt "$BURNERS" ]; do
	burn $$ </dev/null >/dev/null 2>&1 &
	burners="$burners $!"
	n=$((n + 1))
done

set -- -count="$COUNT" -timeout=20m
[ -z "$TESTS" ] || set -- "$@" -run "$TESTS"
# In the background, because the shell runs a trap only after a foreground command has ended.
go test "$@" $PKGS &
gotest=$!
wait "$gotest"
status=$?
gotest=
exit "$status"
