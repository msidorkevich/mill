package plan

import (
	"strings"
	"testing"
)

func TestCheckWarningsFlagBroadGradleTest(t *testing.T) {
	t.Parallel()
	a := task("app-task")
	a.Checks = []string{"./gradlew :app:test"}
	w := mk(a).WarningsFor("./gradlew check")
	if len(w) != 1 || !strings.Contains(w[0], `"app-task"`) || !strings.Contains(w[0], "--tests") {
		t.Errorf("got %v, want one warning naming the task and suggesting --tests", w)
	}
}

func TestCheckWarningsAcceptGradleTestsFilter(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Checks = []string{"./gradlew :app:test --tests 'demo.CalcTest'", "./gradlew :app:compileJava"}
	if w := mk(a).WarningsFor("./gradlew check"); len(w) != 0 {
		t.Errorf("narrow gradle checks warned: %v", w)
	}
}

func TestCoversAllRecognisesGradleCheckCmds(t *testing.T) {
	t.Parallel()
	for cc, want := range map[string]bool{
		"./gradlew check": true, "./gradlew test": true, "gradle check": true, "gradle test": true,
		"./gradlew :app:test": true, "./gradlew :app:test --tests 'x.Y'": false, "./gradlew build -x test": true,
		"./gradlew assemble": false,
	} {
		if got := coversAll(cc); got != want {
			t.Errorf("coversAll(%q) = %v, want %v", cc, got, want)
		}
	}
}

func TestBroadGradleTestStopsAtShellOperators(t *testing.T) {
	t.Parallel()
	if broadGradleTest("./gradlew :app:compileJava && echo test") {
		t.Error("task after && counted")
	}
	if !broadGradleTest("gradle check | tee log") {
		t.Error("gradle check not broad")
	}
}
