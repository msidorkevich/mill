VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/msidorkevich/mill/internal/cli.Version=$(VERSION)
# CI passes GOTESTFLAGS=-count=1 so master is always tested uncached, and runs everything. The mill
# gate scopes the packages of make test to those of the changed files and their direct importers
# (scripts/gate-pkgs.sh) and uses the test cache; CI catches what that leaves out, such as broken
# indirect dependents. make test runs the end-to-end tests (-tags e2e) as make ci does, so the gate
# runs the same tests as CI for the packages it tests.
# The default raises go test's 10m limit per package: internal/cli, with its slow end-to-end tests
# (make ci), takes about 20 minutes on a 3-CPU macOS runner. GOTESTFLAGS=... replaces it, so pass -timeout again with other flags.
GOTESTFLAGS ?= -timeout=20m
# The packages make ci tests. The macOS leg of check.yml sets it to run internal/cli in its own invocations.
CI_PKGS ?= ./...
# Optional path of a JUnit XML report; only gotestsum can write it.
JUNITFILE ?=
# The packages make test runs: those of the changed files the gate names in MILL_GATE_CHANGED_FILES
# and the packages that import them directly. Should the script fail, everything runs. vet and
# vet-darwin vet the same packages in the gate (VET_PKGS).
TEST_PKGS = $(if $(MILL_GATE_CHANGED_FILES),$$(sh scripts/gate-pkgs.sh || echo ./...),./...)
VET_PKGS = $(TEST_PKGS)
# The cheap cross-package contract tests: one "<package> <test regex>" line each in
# scripts/contract-tests.txt. A scoped run may leave their packages out, so make test runs each one
# with go test -run in its package, before the scoped packages. awk writes the commands from the list
# at make time, so make -n shows them; the list is read with 2>/dev/null and a missing file fails
# the test recipe through the test -r check.
CONTRACT_TESTS = $(shell awk 'NF >= 2 { printf "go test $(GOTESTFLAGS) -run \047%s\047 %s || exit 1; ", $$2, $$1 }' scripts/contract-tests.txt 2>/dev/null)

# Runs the tests of the packages in $(2) with the go test flags in $(1). gotestsum is used when it is on PATH: with live
# progress (dots-v2) on a terminal, one line per package and the failed tests otherwise (gate logs,
# CI), because dots-v2 redraws lines and turns a log file into one long line.
# GOTESTSUM_FORMAT overrides the choice.
# When MILL_TEST_REPORT_DIR is set, the go test JSON stream is written there as go-test.json.
# Each branch ends in the test run itself, so its exit status is the recipe's.
define run_tests
if command -v gotestsum >/dev/null 2>&1; then \
	fmt=pkgname-and-test-fails; [ -t 1 ] && fmt=dots-v2; fmt=$${GOTESTSUM_FORMAT:-$$fmt}; \
	set -x; \
	gotestsum --format "$$fmt" $${MILL_TEST_REPORT_DIR:+--jsonfile "$$MILL_TEST_REPORT_DIR/go-test.json"} $(if $(JUNITFILE),--junitfile "$(JUNITFILE)") -- $(1) $(2); \
elif [ -n "$$MILL_TEST_REPORT_DIR" ]; then \
	echo "gotestsum not found: writing go test -json results to $$MILL_TEST_REPORT_DIR/go-test.json"; \
	go test -json $(1) $(2) > "$$MILL_TEST_REPORT_DIR/go-test.json"; \
else \
	set -x; \
	go test $(1) $(2); \
fi
endef

# Runs CONTRACT_TESTS unless the gate script prints ./... (every package, which has the contract tests
# already). A script that fails prints something else, so the contract tests run then. The list must
# exist: test -r fails the recipe when it does not.
define run_contract_tests
[ "$$(sh scripts/gate-pkgs.sh)" = ./... ] || { test -r scripts/contract-tests.txt && { $(CONTRACT_TESTS) true; }; }
endef

# Runs the shell commands $(2) as the step named $(1) and prints one line "<step>: <N>s" with its
# duration in whole seconds (date +%s) whether it passes or fails. The commands run in a subshell, so
# an exit in them ends the step, not the line; the line's exit status is theirs.
define timed
@start=$$(date +%s); ( $(2) ); st=$$?; echo "$(1): $$(( $$(date +%s) - start ))s"; exit $$st
endef

# In the gate (MILL_GATE_CHANGED_FILES set), scripts/gate-steps.sh decides whether step $(1) (fmt, vet
# or lint-workflows) can be skipped. gate_skip is the reason when the script succeeds and prints a line
# starting "skip: ", without that prefix and the step name; it is empty when the script prints run or
# anything else, or fails, so an answer it cannot decide never skips. Without MILL_GATE_CHANGED_FILES
# it is empty and the script is not called. Only shell builtins run.
gate_skip = $(if $(MILL_GATE_CHANGED_FILES),$(call gate_reason,$(1),$(shell MILL_GATE_CHANGED_FILES='$(subst ','\'',$(MILL_GATE_CHANGED_FILES))'; export MILL_GATE_CHANGED_FILES; out=$$(sh scripts/gate-steps.sh $(1) 2>/dev/null) && printf '%s\n' "$$out")))
gate_reason = $(if $(filter skip:,$(firstword $(2))),$(subst skip: $(1): ,,$(2)))
# The shell commands $(2) of step $(1), timed as $@, or, when the gate skips the step, one line saying
# why: "<target> skipped: <reason>" (and no duration line).
gate_step = $(if $(call gate_skip,$(1)),@echo '$@ skipped: $(subst ','\'',$(call gate_skip,$(1)))',$(call timed,$@,$(2)))

.PHONY: check ci fmt vet vet-darwin lint-workflows test flaky stress cache-check build install clean

# The gate for mill itself: formatting, vet, the darwin vet, workflow lint, tests. Zero tokens; no network once the
# pinned actionlint is in the Go module cache. In the gate (MILL_GATE_CHANGED_FILES set) it skips the
# steps the change cannot affect (scripts/gate-steps.sh): fmt and both vets for a docs-only change,
# lint-workflows unless .github/workflows/, scripts/lint-workflows.sh or the Makefile changed. Run by
# hand, without the variable, it runs every step.
check: fmt vet vet-darwin lint-workflows test

# What CI runs: the gate's formatting, vet, darwin vet and workflow lint, then every test once, the ones behind the e2e build
# tag included (the slow end-to-end tests of internal/cli). check leaves those out; vet compiles
# them, so they cannot rot unseen. CI sets no MILL_GATE_CHANGED_FILES, so ci always runs every step.
ci: fmt vet vet-darwin lint-workflows
	$(call timed,test,$(call run_tests,-tags e2e $(GOTESTFLAGS),$(CI_PKGS)))

# Every git a test starts runs without automatic maintenance or gc, so none leaves a
# detached process behind (the same settings internal/testenv.DisableGitMaintenance adds).
check ci test flaky stress cache-check: export GIT_CONFIG_COUNT = 3
check ci test flaky stress cache-check: export GIT_CONFIG_KEY_0 = maintenance.auto
check ci test flaky stress cache-check: export GIT_CONFIG_VALUE_0 = false
check ci test flaky stress cache-check: export GIT_CONFIG_KEY_1 = gc.auto
check ci test flaky stress cache-check: export GIT_CONFIG_VALUE_1 = 0
check ci test flaky stress cache-check: export GIT_CONFIG_KEY_2 = user.useConfigOnly
check ci test flaky stress cache-check: export GIT_CONFIG_VALUE_2 = true

# The tests see no git identity of the machine, like CI: a test that commits without setting a
# name and an email fails here too. user.useConfigOnly (the third GIT_CONFIG_* entry) keeps git
# from guessing an identity from the user and host names. No exported value may contain
# $(CURDIR): Go records the environment variables a test reads as test inputs, so a path that
# differs per checkout or worktree would make those tests miss the test cache every time. For
# the same reason the global config is /dev/null, not a file of the repository.
check ci test flaky stress cache-check: export GIT_CONFIG_NOSYSTEM = 1
check ci test flaky stress cache-check: export GIT_CONFIG_GLOBAL = /dev/null

# Skipped in the gate when only docs changed (scripts/gate-steps.sh fmt); always runs in ci.
fmt:
	$(call gate_step,fmt,out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi)

# Lints .github/workflows with the pinned actionlint, run through go run (scripts/lint-workflows.sh):
# not a go.mod dependency, fetched into the module cache on the first run. Skipped in the gate unless
# .github/workflows/, scripts/lint-workflows.sh or the Makefile changed (scripts/gate-steps.sh
# lint-workflows); always runs in ci.
ACTIONLINT_VERSION = v1.7.12
lint-workflows:
	$(call gate_step,lint-workflows,ACTIONLINT_VERSION=$(ACTIONLINT_VERSION) $(SHELL) scripts/lint-workflows.sh .github/workflows)

# -tags e2e compiles the test files behind //go:build e2e too.
# In the gate (MILL_GATE_CHANGED_FILES set) it vets the packages make test tests; otherwise, or when
# the script prints ./... or fails, ./.... Skipped in the gate when only docs changed
# (scripts/gate-steps.sh vet); always runs in ci.
vet:
	$(call gate_step,vet,go vet -tags e2e $(VET_PKGS))

# Vets the darwin build on any host, with and without the e2e tag, so a darwin-only compile error
# fails the gate on Linux too. CGO is off: the cross-compile needs no darwin C toolchain.
# Scoped to the packages of make test in the gate, and skipped there with vet when only docs changed
# (scripts/gate-steps.sh vet); always runs in ci.
vet-darwin:
	$(call gate_step,vet,GOOS=darwin CGO_ENABLED=0 go vet $(VET_PKGS) && GOOS=darwin CGO_ENABLED=0 go vet -tags e2e $(VET_PKGS))

test:
	$(call timed,test,$(if $(MILL_GATE_CHANGED_FILES),$(call run_contract_tests) && )$(call run_tests,-tags e2e $(GOTESTFLAGS),$(TEST_PKGS)))

# Repeats every test, the e2e ones included, three times under the race detector to expose flaky
# tests. Not part of check.
flaky:
	@$(call run_tests,-tags e2e -count=3 -race -timeout 30m,./...)

# Repeats tests while busy loops overload the CPUs (scripts/stress.sh), to expose tests that depend
# on the speed of the machine. TESTS, PKGS, COUNT and BURNERS are make or environment variables; make
# exports the last three to the script as they are. TESTS is a regexp that usually holds $$, which
# make would expand: $$(value) takes it literally, and unexport keeps make from expanding it for the
# environment. Not part of check.
unexport TESTS
stress:
	TESTS='$(subst ','\'',$(value TESTS))' $(SHELL) scripts/stress.sh

# Checks that go test results are reused in a fresh worktree of HEAD (scripts/cachecheck.sh). It
# runs the whole suite at least once, so it is slow. It checks the commit, not uncommitted files:
# commit first. TOUCH=1 gives every file of the worktree an old modification time. Not part of check.
cache-check:
	TOUCH=$(TOUCH) $(SHELL) scripts/cachecheck.sh

build:
	go build -ldflags "$(LDFLAGS)" -o bin/mill ./cmd/mill

# Installs the binary you run day to day. Only install from a merged main (dogfood rule 1).
install:
	go install -ldflags "$(LDFLAGS)" ./cmd/mill

clean:
	rm -rf bin
