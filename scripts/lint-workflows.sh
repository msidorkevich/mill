#!/bin/sh
# Lints the GitHub workflow files (*.yml, *.yaml) of directory $1 (default .github/workflows) with
# actionlint. ACTIONLINT_VERSION names the version (the Makefile pins it). actionlint runs through
# go run, so nothing is installed and go.mod does not change; the module cache holds it after the
# first run. Prints actionlint's file:line:col findings and exits 1 when there are any. When go
# cannot build or fetch actionlint, its error is printed and the script exits 1: it never reports
# success without linting.
set -eu

dir=${1:-.github/workflows}
version=${ACTIONLINT_VERSION:-}
if [ -z "$version" ]; then
	echo "lint-workflows: ACTIONLINT_VERSION is not set; run it through make lint-workflows" >&2
	exit 1
fi
if [ ! -d "$dir" ]; then
	echo "lint-workflows: $dir is not a directory; pass the workflow directory as the argument" >&2
	exit 1
fi

# The files, as arguments of this shell: names with spaces survive.
set --
for f in "$dir"/*.yml "$dir"/*.yaml; do
	[ -e "$f" ] && set -- "$@" "$f"
done
if [ $# -eq 0 ]; then
	echo "lint-workflows: no *.yml or *.yaml file in $dir; pass the workflow directory as the argument" >&2
	exit 1
fi

if ! command -v shellcheck >/dev/null 2>&1; then
	echo "lint-workflows: shellcheck is not on PATH; the shellcheck pass of run: scripts was skipped"
fi

# The module cache first, as a file:// proxy (GOPROXY=off also stops go from reading the module's
# deprecation info, so it cannot be used): when the pinned actionlint is cached (every run after
# the first), nothing touches the network, so an offline or slow network cannot fail the lint. Only a
# cache miss goes on to the configured proxy.
status=0
modcache=$(go env GOMODCACHE) || {
	echo "lint-workflows: go env GOMODCACHE failed; check that go is on PATH and works" >&2
	exit 1
}
offline="file://$modcache/cache/download"
actionlint="github.com/rhysd/actionlint/cmd/actionlint@$version"
cached=0
if GOPROXY="$offline" go run "$actionlint" -version >/dev/null 2>&1; then
	cached=1
fi
if [ "$cached" -eq 1 ]; then
	GOPROXY="$offline" go run "$actionlint" -no-color "$@" || status=$?
else
	echo "lint-workflows: actionlint $version is not in the Go module cache; fetching it (needs the network once)" >&2
	go run "$actionlint" -no-color "$@" || status=$?
fi
if [ "$status" -ne 0 ]; then
	echo "lint-workflows: actionlint $version failed with status $status (findings above, or go could not build or fetch it: when the module cache lacks it and the network is unreachable, run make lint-workflows once with network access); fix the findings and run make lint-workflows again" >&2
	exit 1
fi
