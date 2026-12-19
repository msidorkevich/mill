#!/bin/sh
# Repeats tests while busy loops overload the CPUs, to expose tests whose outcome depends on how
# fast the machine is. `make stress` runs it. Settings, from the environment:
#   TESTS    go test -run regexp (default: all tests)
#   PKGS     space-separated packages (default: ./...)
#   COUNT    how often each test runs (default: 3)
#   BURNERS  number of busy loops (default: 4 per CPU)
# With BURNERS unset, the script starts no busy loops when the one-minute load average is at least
# twice the CPU count or the machine runs on battery: it prints the reason and still runs go test.
# Set BURNERS to start loops anyway; that skips both checks. If the load or the power state cannot
# be read, it fails and says to set BURNERS. It reads them with sysctl and pmset on macOS, and on
# Linux from $MILL_STRESS_PROC/loadavg (default /proc) and the power_supply directories under
# $MILL_STRESS_POWER_SUPPLY (default /sys/class/power_supply).
# It exits with go test's status.

fail() {
	echo "stress: $*" >&2
	exit 1
}

# Prints the first line of the file $1; fails when it cannot be read. No external command: the
# tests run with a PATH of fakes.
firstline() {
	line=
	{ read -r line < "$1"; } 2>/dev/null || [ -n "$line" ] || return 1
	printf '%s\n' "$line"
}

TESTS=${TESTS-}
PKGS=${PKGS:-./...}
COUNT=${COUNT:-3}
skip=
if [ -z "${BURNERS-}" ]; then
	cpus=$(getconf _NPROCESSORS_ONLN) || cpus=
	case $cpus in
	'' | *[!0-9]*) fail "cannot read the number of CPUs (getconf _NPROCESSORS_ONLN); set BURNERS to the number of busy loops to start" ;;
	esac
	BURNERS=$((cpus * 4))

	kernel=$(uname -s) || kernel=
	# The one-minute load average in hundredths.
	case $kernel in
	Darwin)
		raw=$(sysctl -n vm.loadavg) || raw=
		src="sysctl -n vm.loadavg"
		;;
	Linux)
		src="${MILL_STRESS_PROC:-/proc}/loadavg"
		raw=$(firstline "$src") || raw=
		;;
	*) fail "cannot tell the operating system (uname -s printed '$kernel'); set BURNERS to the number of busy loops to start" ;;
	esac
	set -- $raw
	[ "$1" = "{" ] && shift
	load=${1-}
	case $load in
	[0-9]* | .[0-9]*) ;;
	*) fail "cannot read the load average from $src; set BURNERS to the number of busy loops to start" ;;
	esac
	whole=${load%%.*}
	frac=
	case $load in
	*.*) frac=${load#*.} ;;
	esac
	whole=${whole:-0}
	frac=${frac}00
	frac=${frac%"${frac#??}"}
	case $whole$frac in
	*[!0-9]*) fail "cannot read the load average from $src (got '$load'); set BURNERS to the number of busy loops to start" ;;
	esac
	# No leading zeros: a shell would read them as octal.
	while [ "${whole#0}" != "$whole" ]; do whole=${whole#0}; done
	while [ "${frac#0}" != "$frac" ]; do frac=${frac#0}; done
	load100=$((${whole:-0} * 100 + ${frac:-0}))
	if [ "$load100" -ge $((cpus * 200)) ]; then
		skip="the load average is $load, at least twice the $cpus CPUs"
	fi

	if [ -z "$skip" ]; then
		battery=
		case $kernel in
		Darwin)
			batt=$(pmset -g batt) || fail "cannot read the power state (pmset -g batt failed); set BURNERS to the number of busy loops to start"
			case $batt in
			*"Battery Power"*) battery=1 ;;
			*"AC Power"*) ;;
			*) fail "cannot tell from pmset -g batt whether the machine runs on battery; set BURNERS to the number of busy loops to start" ;;
			esac
			;;
		Linux)
			supplies=${MILL_STRESS_POWER_SUPPLY:-/sys/class/power_supply}
			mains_on= mains_off= discharging=
			for dir in "$supplies"/*; do
				[ -e "$dir" ] || continue
				type=$(firstline "$dir/type") || fail "cannot read $dir/type; set BURNERS to the number of busy loops to start"
				case $type in
				Mains)
					online=$(firstline "$dir/online") || fail "cannot read $dir/online; set BURNERS to the number of busy loops to start"
					case $online in
					1) mains_on=1 ;;
					0) mains_off=1 ;;
					*) fail "cannot tell from $dir/online ('$online') whether the machine runs on battery; set BURNERS to the number of busy loops to start" ;;
					esac
					;;
				Battery)
					status=$(firstline "$dir/status") || fail "cannot read $dir/status; set BURNERS to the number of busy loops to start"
					[ "$status" != Discharging ] || discharging=1
					;;
				esac
			done
			if [ -z "$mains_on" ] && { [ -n "$mains_off" ] || [ -n "$discharging" ]; }; then
				battery=1
			fi
			;;
		esac
		[ -z "$battery" ] || skip="the machine runs on battery"
	fi
	if [ -n "$skip" ]; then
		echo "stress: $skip, so no busy loops start; set BURNERS to the number of busy loops for the full stress"
		BURNERS=0
	fi
fi
case $BURNERS in
*[!0-9]*) fail "BURNERS=$BURNERS is not a number; set it to the number of busy loops to start" ;;
esac
[ "$BURNERS" -gt 0 ] || [ -n "$skip" ] || fail "BURNERS=$BURNERS starts no busy loop; set it to 1 or more"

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

[ -n "$skip" ] || echo "stress: starting $BURNERS busy loops"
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
