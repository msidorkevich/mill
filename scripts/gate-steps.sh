#!/bin/sh
# Decides whether a gate step must run. Run it from the repository root: sh scripts/gate-steps.sh STEP,
# with STEP being fmt, vet or lint-workflows. It prints one line: run, or skip: <reason>.
# MILL_GATE_CHANGED_FILES names a file listing the changed paths, one per line and relative to the
# root. Without such a list, or with a list holding no path, every step runs. lint-workflows runs
# when .github/workflows/, scripts/lint-workflows.sh or the Makefile changed. fmt and vet are skipped
# when every path is docs-only (the set gate-pkgs.sh maps to ./internal/repotest). Only shell
# builtins are used. An unknown STEP, or a list that exists but cannot be read, ends with a failure.
set -eu

usage() {
	echo "usage: sh scripts/gate-steps.sh fmt|vet|lint-workflows" >&2
	exit 2
}

if [ $# -ne 1 ]; then usage; fi
step=$1
case $step in
fmt | vet | lint-workflows) ;;
*)
	echo "gate-steps.sh: unknown step '$step'" >&2
	usage
	;;
esac

list=${MILL_GATE_CHANGED_FILES:-}
if [ -z "$list" ] || [ ! -f "$list" ]; then
	echo run
	exit 0
fi

any=
needed=
# Read on descriptor 3, so a list that cannot be read ends the script with a failure.
exec 3<"$list"
while IFS= read -r path <&3 || [ -n "$path" ]; do
	case $path in
	'') continue ;;
	esac
	any=1
	case $step in
	lint-workflows)
		case $path in
		.github/workflows/* | scripts/lint-workflows.sh | Makefile) needed=1 ;;
		esac
		;;
	*)
		case $path in
		docs/*.go) needed=1 ;;
		docs/* | README.md | CLAUDE.md | AUDIT.md | .mill/*) ;;
		*) needed=1 ;;
		esac
		;;
	esac
done

if [ -z "$any" ] || [ -n "$needed" ]; then
	echo run
	exit 0
fi
case $step in
lint-workflows) echo "skip: lint-workflows: no change to .github/workflows/, scripts/lint-workflows.sh or the Makefile" ;;
*) echo "skip: $step: only docs changed (no Go package or file the Go build reads)" ;;
esac
