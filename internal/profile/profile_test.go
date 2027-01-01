package profile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

// load parses the named profile through config.Load from a temporary config.toml.
func load(t *testing.T, name string) config.Config {
	t.Helper()
	text, err := Text(name)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("profile %s does not load: %v", name, err)
	}
	return cfg
}

func TestProfileFilesListed(t *testing.T) {
	t.Parallel()
	if got := Names(); !reflect.DeepEqual(got, []string{"go", "gradle"}) {
		t.Fatalf("Names() = %q", got)
	}
	if _, err := Text("rust"); err == nil || !strings.Contains(err.Error(), "go, gradle") {
		t.Fatalf("Text(rust) err = %v, want one listing the profiles", err)
	}
}

func TestProfileFilesHoldOnlyTopLevelKeys(t *testing.T) {
	t.Parallel()
	for _, name := range Names() {
		text, err := Text(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, l := range strings.Split(text, "\n") {
			s := strings.TrimSpace(l)
			if strings.HasPrefix(s, "#") || (strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && !strings.HasPrefix(l, " ")) {
				t.Errorf("%s.toml line %d is a comment or table header, want data keys only: %s", name, i+1, l)
			}
		}
	}
}

func TestProfileFilesParse(t *testing.T) {
	t.Parallel()
	for _, name := range Names() {
		cfg := load(t, name)
		if cfg.NarrowCheck == "" || cfg.VerifyHint == "" || len(cfg.BroadChecks) == 0 || len(cfg.CoveringChecks) == 0 ||
			len(cfg.SkipPatterns) == 0 {
			t.Errorf("profile %s misses keys: %+v", name, cfg)
		}
	}
	g := load(t, "gradle")
	if g.CheckCmd != "./gradlew check" || !reflect.DeepEqual(g.TestReports, []string{"**/build/test-results/**/TEST-*.xml"}) ||
		!reflect.DeepEqual(g.GateEnv, []string{"GRADLE_OPTS=-Dorg.gradle.daemon.idletimeout=60000"}) ||
		!reflect.DeepEqual(g.AgentEnv, []string{"GRADLE_OPTS=-Dorg.gradle.workers.max=2"}) ||
		!reflect.DeepEqual(g.EnvAllow, []string{"JAVA_HOME", "GRADLE_USER_HOME"}) ||
		!reflect.DeepEqual(g.DoctorCmds, []string{"./gradlew --version"}) ||
		!reflect.DeepEqual(g.IgnoredPaths, []string{"build/", ".gradle/"}) {
		t.Errorf("gradle profile = %+v", g)
	}
	if !strings.Contains(g.VerifyHint, "<pkg.Class.method>") {
		t.Errorf("gradle verify_hint does not mention the method form: %q", g.VerifyHint)
	}
}

func TestProfileFilesCarryAgentEnv(t *testing.T) {
	t.Parallel()
	if got := load(t, "go").AgentEnv; !reflect.DeepEqual(got, []string{"GOFLAGS=-p=2"}) {
		t.Errorf("go profile agent_env = %q, want GOFLAGS=-p=2", got)
	}
	if got := load(t, "gradle").AgentEnv; !reflect.DeepEqual(got, []string{"GRADLE_OPTS=-Dorg.gradle.workers.max=2"}) {
		t.Errorf("gradle profile agent_env = %q, want GRADLE_OPTS=-Dorg.gradle.workers.max=2", got)
	}
}

func anyMatches(rules []config.CheckRule, cmd string) bool {
	for _, r := range rules {
		if r.Matches(cmd) {
			return true
		}
	}
	return false
}

func TestProfileFilesGoBroadChecks(t *testing.T) {
	t.Parallel()
	cfg := load(t, "go")
	tests := []struct {
		cmd  string
		want bool
	}{
		{"go test ./x/", true},
		{"go test -count=1 ./...", true},
		{"go build ./... && go test ./x/", true},
		{"go test -run X ./x/", false},
		{"go test -run=X ./x/", false},
		{"go test ./x/ --run X", false},
		{"go vet ./...", false},
		{"make check", false},
	}
	for _, tt := range tests {
		if got := anyMatches(cfg.BroadChecks, tt.cmd); got != tt.want {
			t.Errorf("go broad_checks on %q = %v, want %v", tt.cmd, got, tt.want)
		}
	}
}

func TestProfileFilesGoCoveringChecks(t *testing.T) {
	t.Parallel()
	cfg := load(t, "go")
	tests := []struct {
		cmd  string
		want bool
	}{
		{"go test ./...", true},
		{"go build ./... && go test  -count=1 ./...", false},
		{"go vet ./... && go test ./...", true},
		{"make check", true},
		{"make check GOTESTFLAGS=-count=1", true},
		{"make checkall", false},
		{"go test ./x/", false},
	}
	for _, tt := range tests {
		if got := anyMatches(cfg.CoveringChecks, tt.cmd); got != tt.want {
			t.Errorf("go covering_checks on %q = %v, want %v", tt.cmd, got, tt.want)
		}
	}
}

func TestProfileFilesGradleBroadChecks(t *testing.T) {
	t.Parallel()
	cfg := load(t, "gradle")
	tests := []struct {
		cmd  string
		want bool
	}{
		{"./gradlew test", true},
		{"./gradlew check", true},
		{"./gradlew :app:test", true},
		{"./gradlew --offline :lib:check", true},
		{"gradle test", true},
		{"tools/gradlew test", true},
		{"./gradlew :app:test --tests 'a.B'", false},
		{"./gradlew :app:test --tests='a.B'", false},
		{"./gradlew build", false},
		{"./gradlew build && echo test", false},
		{"go test ./...", false},
	}
	for _, tt := range tests {
		if got := anyMatches(cfg.BroadChecks, tt.cmd); got != tt.want {
			t.Errorf("gradle broad_checks on %q = %v, want %v", tt.cmd, got, tt.want)
		}
		if got := anyMatches(cfg.CoveringChecks, tt.cmd); got != tt.want {
			t.Errorf("gradle covering_checks on %q = %v, want %v", tt.cmd, got, tt.want)
		}
	}
}

func TestProfileFilesGradleSparesDaemon(t *testing.T) {
	t.Parallel()
	rules := load(t, "gradle").SpareProcessRegexps()
	spared := func(cmdline string) bool {
		for _, re := range rules {
			if re.MatchString(cmdline) {
				return true
			}
		}
		return false
	}
	tests := []struct {
		cmdline string
		want    bool
	}{
		{"/usr/lib/jvm/java-21/bin/java --add-opens=java.base/java.util=ALL-UNNAMED -Xmx512m -Dfile.encoding=UTF-8 -cp /home/u/.gradle/wrapper/dists/gradle-9.9.3-bin/abc/gradle-9.9.3/lib/gradle-daemon-main-9.9.3.jar org.gradle.launcher.daemon.bootstrap.GradleDaemon 9.9.3", true},
		{"/path/java -cp /path/gradle-wrapper.jar org.gradle.wrapper.GradleWrapperMain check", false},
		{"/path/java -cp /path/gradle-worker.jar worker.org.gradle.process.internal.worker.GradleWorkerMain 'Gradle Test Executor 1'", false},
		{"/bin/sh ./gradlew check", false},
	}
	for _, tt := range tests {
		if got := spared(tt.cmdline); got != tt.want {
			t.Errorf("gradle spare_processes on %q = %v, want %v", tt.cmdline, got, tt.want)
		}
	}
	if g := load(t, "go"); len(g.SpareProcesses) != 0 {
		t.Errorf("go profile spare_processes = %q, want none", g.SpareProcesses)
	}
}

func TestProfileFilesGoRerun(t *testing.T) {
	t.Parallel()
	r := load(t, "go").Rerun
	if r == nil || r.Cmd != "go test -v -run {tests} {args}" {
		t.Fatalf("rerun = %+v", r)
	}
	tests := []struct {
		cmd      string
		want     bool
		wantArgs string
	}{
		{"go test ./x/", true, "./x/"},
		{"go test -count=1 -race ./...", true, "-count=1 -race ./..."},
		{"go test -run X ./x/", false, ""},
		{"go test -run=X ./x/", false, ""},
		{"go test --run X ./x/", false, ""},
		{"go test ./x/ -args -v", false, ""},
		{"go test ./... && echo", false, ""},
		{"go test ./... | tee out", false, ""},
		{"go test $(go list ./...)", false, ""},
		{"go test './x/'", false, ""},
		{"go vet ./...", false, ""},
		{"make check", false, ""},
	}
	match := r.MatchRegexp()
	for _, tt := range tests {
		m := match.FindStringSubmatch(tt.cmd)
		got := m != nil && (r.ExceptRegexp() == nil || !r.ExceptRegexp().MatchString(tt.cmd))
		if got != tt.want {
			t.Errorf("go rerun on %q = %v, want %v", tt.cmd, got, tt.want)
			continue
		}
		if got && m[match.SubexpIndex("args")] != tt.wantArgs {
			t.Errorf("go rerun args of %q = %q, want %q", tt.cmd, m[match.SubexpIndex("args")], tt.wantArgs)
		}
	}
}

func TestProfileFilesGradleRerun(t *testing.T) {
	t.Parallel()
	r := load(t, "gradle").Rerun
	if r == nil || r.Cmd != "./gradlew {args} {tests}" || r.Test != "--tests '{test}'" || r.Module != ":{module}:test" {
		t.Fatalf("rerun = %+v", r)
	}
	tests := []struct {
		cmd      string
		want     bool
		wantArgs string
	}{
		{"./gradlew check", true, "check"},
		{"./gradlew :app:test", true, ":app:test"},
		{"./gradlew --offline :lib:check", true, "--offline :lib:check"},
		{"gradle test", true, "test"},
		{"tools/gradlew test", true, "test"},
		{"./gradlew :app:test --tests 'a.B'", false, ""},
		{"./gradlew :app:test --tests='a.B'", false, ""},
		{"./gradlew build", false, ""},
		{"./gradlew checkstyle", false, ""},
		{"./gradlew test && echo", false, ""},
		{"go test ./...", false, ""},
	}
	match := r.MatchRegexp()
	for _, tt := range tests {
		m := match.FindStringSubmatch(tt.cmd)
		got := m != nil && (r.ExceptRegexp() == nil || !r.ExceptRegexp().MatchString(tt.cmd))
		if got != tt.want {
			t.Errorf("gradle rerun on %q = %v, want %v", tt.cmd, got, tt.want)
			continue
		}
		if got && m[match.SubexpIndex("args")] != tt.wantArgs {
			t.Errorf("gradle rerun args of %q = %q, want %q", tt.cmd, m[match.SubexpIndex("args")], tt.wantArgs)
		}
	}
}

func TestProfileFilesSkipPatterns(t *testing.T) {
	t.Parallel()
	goSkip := load(t, "go").SkipPatterns
	if len(goSkip) != 1 || !reflect.DeepEqual(goSkip[0].Files, []string{"*_test.go"}) || !reflect.DeepEqual(goSkip[0].Comments, []string{"//"}) {
		t.Fatalf("go skip_patterns = %+v", goSkip)
	}
	for src, want := range map[string]bool{`t.Skip("flaky")`: true, `s.Skipf("x %d", 1)`: true, `s.T().Skip("x")`: false, `t.SkipNow()`: true, `t.Skipped()`: false} {
		if got := goSkip[0].PatternRegexp().MatchString(src); got != want {
			t.Errorf("go skip pattern on %q = %v, want %v", src, got, want)
		}
	}

	gradle := load(t, "gradle").SkipPatterns
	if len(gradle) != 2 || !gradle[0].NextDeclaration || gradle[1].NextDeclaration {
		t.Fatalf("gradle skip_patterns = %+v", gradle)
	}
	ann, assume := gradle[0].PatternRegexp(), gradle[1].PatternRegexp()
	for src, reason := range map[string]string{
		`@Disabled("flaky on CI")`:       `"flaky on CI")`,
		`@Ignore(value = "later")`:       `"later")`,
		`@Disabled`:                      ``,
		`  @Ignore  ( "x" ) void a() {}`: `"x" ) void a() {}`,
	} {
		loc := ann.FindStringIndex(src)
		if loc == nil || src[loc[1]:] != reason {
			t.Errorf("annotation pattern on %q leaves %q, want %q", src, src[loc[1]:], reason)
		}
	}
	for src, want := range map[string]bool{`Assumptions.assumeTrue(false, "x");`: true, `Assume.assumeThat(a, b);`: true, `assumeTrue(x);`: false} {
		if got := assume.MatchString(src); got != want {
			t.Errorf("assume pattern on %q = %v, want %v", src, got, want)
		}
	}
	decls := gradle[0].DeclarationRegexps()
	for src, want := range map[string][2]string{
		"public class FooTest {":          {"FooTest", ""},
		"    fun `works well`() {":        {"", ""},
		"    fun worksWell() {":           {"", "worksWell"},
		"    public void testBar() {":     {"", "testBar"},
		"    void testBaz() throws E {":   {"", "testBaz"},
		"    assertEquals(1, x);":         {"", ""},
		"    @Disabled(\"x\") void a() {": {"", ""},
	} {
		var class, method string
		for _, d := range decls {
			m := d.FindStringSubmatch(src)
			if m == nil {
				continue
			}
			if i := d.SubexpIndex("class"); i > 0 && class == "" {
				class = m[i]
			}
			if i := d.SubexpIndex("method"); i > 0 && method == "" {
				method = m[i]
			}
		}
		if class != want[0] || method != want[1] {
			t.Errorf("declarations on %q = (%q, %q), want %q", src, class, method, want)
		}
	}
	if !reflect.DeepEqual(gradle[0].NotMethods, []string{"return", "new", "else", "throw", "case", "assert"}) {
		t.Errorf("not_methods = %q", gradle[0].NotMethods)
	}
}

func TestProfileDetect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		files []string
		want  string
	}{
		{"go.mod", []string{"go.mod"}, "go"},
		{"go.mod wins over gradle", []string{"go.mod", "gradlew", "build.gradle"}, "go"},
		{"gradlew and build.gradle.kts", []string{"gradlew", "build.gradle.kts"}, "gradle"},
		{"gradlew and settings.gradle", []string{"gradlew", "settings.gradle"}, "gradle"},
		{"gradlew alone", []string{"gradlew"}, ""},
		{"build file without gradlew", []string{"build.gradle"}, ""},
		{"empty", nil, ""},
	}
	for _, tt := range tests {
		root := t.TempDir()
		for _, f := range tt.files {
			if err := os.WriteFile(filepath.Join(root, f), []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := Detect(root)
		if err != nil || got != tt.want {
			t.Errorf("%s: Detect = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

func TestProfileDetectIgnoresGoModDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "go.mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := Detect(root); err != nil || got != "" {
		t.Fatalf("Detect = %q, %v; want \"\"", got, err)
	}
}
