package plan

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

// goToolchain is a Go project's toolchain rules, written out here so the tests do not
// depend on any built-in profile.
var goToolchain = Toolchain{
	Covering:    []config.CheckRule{{Pattern: `^make check\b`}, {Pattern: `go test (.* )?\./\.\.\.`}},
	Broad:       []config.CheckRule{{Pattern: `(^|[;&|]\s*)go test\b`, Except: `\s-{1,2}run[\s=]`}},
	NarrowCheck: "go test -run 'TestName' ./pkg/",
}

// gradleToolchain is a Gradle project's toolchain rules.
var gradleToolchain = Toolchain{
	Covering:    []config.CheckRule{{Pattern: `(^|/)gradlew?\b.*\b(test|check)\b`, Except: `--tests`}},
	Broad:       []config.CheckRule{{Pattern: `(^|/)gradlew?\s+(\S+\s+)*(\S*:)?(test|check)(\s|$)`, Except: `--tests`}},
	NarrowCheck: "./gradlew :<module>:test --tests '<pkg.Class>'",
}

func TestBroadCheckWarnedWhenCheckCmdCoversAll(t *testing.T) {
	t.Parallel()
	a := task("foo-task")
	a.Checks = []string{"go test ./pkg/", "go test -run X ./pkg/", "true"}
	for _, cc := range []string{"make check", "gofmt -l . && go test ./..."} {
		p := mk(a)
		w := p.WarningsFor(cc, goToolchain)
		want := "task \"foo-task\" check \"go test ./pkg/\" is a broad test run (matches broad_checks), but the gate already runs check_cmd (" +
			cc + ") over everything; narrow it, e.g. `go test -run 'TestName' ./pkg/`"
		if len(w) != 1 || w[0] != want {
			t.Errorf("check_cmd %q: got %q, want only %q", cc, w, want)
		}
		if err := p.Validate(Options{}); err != nil {
			t.Errorf("warnings must not fail validation: %v", err)
		}
	}

	g := task("app-task")
	g.Checks = []string{"./gradlew :app:test", "./gradlew :app:test --tests 'demo.CalcTest'", "./gradlew :app:compileJava"}
	w := mk(g).WarningsFor("./gradlew check", gradleToolchain)
	if len(w) != 1 || !strings.Contains(w[0], `check "./gradlew :app:test" is a broad test run`) || !strings.HasSuffix(w[0], "e.g. `./gradlew :<module>:test --tests '<pkg.Class>'`") {
		t.Errorf("gradle: got %q, want one warning for ./gradlew :app:test", w)
	}
}

func TestBroadCheckWarningOmitsExampleWithoutNarrowCheck(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"go test ./pkg/"}
	tc := goToolchain
	tc.NarrowCheck = ""
	w := mk(a).WarningsFor("make check", tc)
	if len(w) != 1 || !strings.HasSuffix(w[0], "over everything; narrow it") {
		t.Errorf("got %q, want one warning ending at \"narrow it\"", w)
	}
}

func TestBroadCheckNotWarnedWhenCheckCmdNotCovering(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"go test ./internal/foo/"}
	if w := mk(a).WarningsFor("go vet ./...", goToolchain); len(w) != 0 {
		t.Errorf("warned although check_cmd matches no covering rule: %v", w)
	}
}

func TestBroadCheckNotWarnedWithoutToolchainRules(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"go test ./pkg/", "./gradlew test", "make check"}
	p := mk(a)
	for _, cc := range []string{"make check", "./gradlew check", ""} {
		if w := p.WarningsFor(cc, Toolchain{}); len(w) != 0 {
			t.Errorf("check_cmd %q: warned without rules: %v", cc, w)
		}
		if w := p.WarningsFor(cc, Toolchain{Covering: goToolchain.Covering}); len(w) != 0 {
			t.Errorf("check_cmd %q: warned without broad rules: %v", cc, w)
		}
		if w := p.WarningsFor(cc, Toolchain{Broad: goToolchain.Broad}); len(w) != 0 {
			t.Errorf("check_cmd %q: warned without covering rules: %v", cc, w)
		}
	}
	if err := p.Validate(Options{}); err != nil {
		t.Errorf("plan without rules failed validation: %v", err)
	}
}

func TestBroadCheckExceptSuppressesWarning(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"go test -run TestX ./internal/foo/", "go test -run=TestX ./...", "go test ./internal/foo/"}
	w := mk(a).WarningsFor("make check", goToolchain)
	if len(w) != 1 || !strings.Contains(w[0], `check "go test ./internal/foo/"`) {
		t.Errorf("got %q, want only the check without -run warned", w)
	}
	tc := goToolchain
	tc.Covering = []config.CheckRule{{Pattern: `^make check`, Except: `GOTESTFLAGS`}}
	if w := mk(a).WarningsFor("make check GOTESTFLAGS=-count=1", tc); len(w) != 0 {
		t.Errorf("covering except did not suppress the warning: %v", w)
	}
}

func TestBroadCheckWarningsAreTheBroadPartOfWarningsFor(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"go test ./pkg/", "go test -run X ./pkg/"}
	b := task("b")
	b.Checks = []string{"go test ./other/"}
	p := mk(a, b)
	got := p.BroadCheckWarnings("make check", goToolchain)
	if len(got) != 2 || !strings.Contains(got[0], `task "a" check "go test ./pkg/"`) || !strings.Contains(got[1], `task "b" check "go test ./other/"`) {
		t.Errorf("BroadCheckWarnings = %q, want one per broad check", got)
	}
	all := p.WarningsFor("make check", goToolchain)
	for _, w := range got {
		if !slices.Contains(all, w) {
			t.Errorf("WarningsFor lacks %q", w)
		}
	}
	if w := p.BroadCheckWarnings("make check", Toolchain{}); w != nil {
		t.Errorf("empty toolchain: got %q", w)
	}
	if w := p.BroadCheckWarnings("go vet ./pkg/", goToolchain); w != nil {
		t.Errorf("uncovered check_cmd: got %q", w)
	}
}
