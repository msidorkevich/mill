#!/bin/sh
# Prints the go test package arguments of `make test`. Run it from the repository root.
# MILL_GATE_CHANGED_FILES names a file listing the changed paths, one per line and relative to the
# root: the output is the packages holding them and the packages of the module that import one of
# them directly (from code or tests), found with go list. Without such a list, when a change can
# affect any package or when go list fails, the output is ./...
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

# Prints a one-line reason for running every package on stderr and ./... on stdout, and ends the
# script.
everything() {
	echo "gate-pkgs.sh: $1; running every package" >&2
	echo ./...
	exit 0
}

# The packages of the module that import a changed package, from its code or its tests, run too.
# Only direct importers are added.
errs=$(mktemp) || everything "cannot create a temporary file"
trap 'rm -f "$errs"' EXIT
if ! mod=$(go list -m -f '{{.Path}} {{.Dir}}' 2>"$errs"); then
	everything "go list -m failed: $(head -n 1 "$errs")"
fi
modpath=${mod%% *}
moddir=${mod#* }
if [ -z "$modpath" ] || [ -z "$moddir" ] || [ "$modpath" = "$mod" ]; then
	everything "go list -m printed no module path and directory"
fi
if ! listed=$(go list -e -f '{{.ImportPath}} {{join .Imports ","}},{{join .TestImports ","}},{{join .XTestImports ","}} {{.Dir}}' ./... 2>"$errs"); then
	everything "go list ./... failed: $(head -n 1 "$errs")"
fi
changed=$(printf '%s' "$pkgs" | LC_ALL=C sort -u)
# Each line of $listed is the import path, the imports joined with commas and the directory. The
# values reach awk through the environment, which keeps their newlines and backslashes.
if ! dependents=$(printf '%s\n' "$listed" | MODPATH=$modpath MODDIR=$moddir CHANGED=$changed awk '
BEGIN {
	modpath = ENVIRON["MODPATH"]
	moddir = ENVIRON["MODDIR"]
	n = split(ENVIRON["CHANGED"], dirs, "\n")
	for (i = 1; i <= n; i++) {
		d = dirs[i]
		if (d == ".") want[modpath] = 1
		else if (substr(d, 1, 2) == "./") want[modpath "/" substr(d, 3)] = 1
	}
}
NF >= 3 {
	dir = substr($0, length($1) + length($2) + 3)
	m = split($2, imports, ",")
	for (i = 1; i <= m; i++) {
		if (!(imports[i] in want)) continue
		if (dir == moddir) print "."
		else if (substr(dir, 1, length(moddir) + 1) == moddir "/") print "./" substr(dir, length(moddir) + 2)
		break
	}
}'); then
	everything "cannot read the importers from go list"
fi
sorted=$(printf '%s\n%s\n' "$changed" "$dependents" | grep -v '^$' | LC_ALL=C sort -u)
set -f
# Unquoted: the lines become one line.
echo $sorted
