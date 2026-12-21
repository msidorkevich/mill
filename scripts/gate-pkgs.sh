#!/bin/sh
# Prints the go test package arguments of `make test`. Run it from the repository root.
# MILL_GATE_CHANGED_FILES names a file listing the changed paths, one per line and relative to the
# root: the output is the packages holding them, without their dependents. Without such a list, or
# when a change can affect any package, the output is ./...
set -eu

list=${MILL_GATE_CHANGED_FILES:-}
if [ -z "$list" ] || [ ! -f "$list" ]; then
	echo ./...
	exit 0
fi

# Succeeds when directory $1 can be a package of the module (go skips testdata, _* and .*) and
# holds a .go file.
is_package() {
	case "/$1/" in
	*/testdata/* | */_* | */.[!.]*) return 1 ;;
	esac
	for f in "$1"/*.go; do
		if [ -f "$f" ]; then return 0; fi
	done
	return 1
}

# Prints the package of path $1: the nearest directory at or above it that is one.
package_of() {
	d=$1
	found=
	while :; do
		# A directory with its own go.mod is another module, with everything below it.
		if [ "$d" != . ] && [ -f "$d/go.mod" ]; then
			found=
		elif [ -z "$found" ] && is_package "$d"; then
			found=$d
		fi
		case $d in
		.) break ;;
		*/*) d=${d%/*} ;;
		*) d=. ;;
		esac
	done
	case $found in
	'') echo ./internal/repotest ;;
	.) echo . ;;
	*) echo "./$found" ;;
	esac
}

pkgs=
# Read on descriptor 3, so a list that cannot be read ends the script with a failure.
exec 3<"$list"
while IFS= read -r path <&3 || [ -n "$path" ]; do
	case $path in
	'') continue ;;
	go.mod | go.sum | Makefile | scripts/* | .github/*)
		echo ./...
		exit 0
		;;
	docs/* | README.md | CLAUDE.md | AUDIT.md | .mill/*) pkg=./internal/repotest ;;
	*) pkg=$(package_of "$path") ;;
	esac
	pkgs="$pkgs$pkg
"
done

# A list without paths does not say what changed.
if [ -z "$pkgs" ]; then
	echo ./...
	exit 0
fi
sorted=$(printf '%s' "$pkgs" | LC_ALL=C sort -u)
set -f
# Unquoted: the lines become one line.
echo $sorted
