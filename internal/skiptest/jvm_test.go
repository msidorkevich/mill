package skiptest

import (
	"strconv"
	"testing"
)

const javaBase = "package demo;\n\npublic class CalcTest {\n}\n"

func TestJavaDisabledAnnotationReportsFileLineAndReason(t *testing.T) {
	f := "app/src/test/java/demo/CalcTest.java"
	dir, start := repo(t, map[string]string{f: javaBase})
	head := commit(t, dir, map[string]string{f: "package demo;\n\npublic class CalcTest {\n    @Disabled(\"flaky\")\n    @Test\n    void adds() {\n    }\n}\n"})
	got := added(t, dir, start, head)
	if len(got) != 1 || got[0].File != f || got[0].Line != 4 || got[0].Reason != "flaky" {
		t.Fatalf("skips = %+v", got)
	}
	named := Name(got, []Skipped{{Name: "demo.CalcTest.adds()"}, {Name: "demo.CalcTest.other()"}})
	if named[0].Test != "demo.CalcTest.adds()" {
		t.Fatalf("Test = %q", named[0].Test)
	}
}

func TestJavaAndKotlinIgnoreAndAssumeCallsAreReported(t *testing.T) {
	java := "src/test/java/A.java"
	kt := "mod/src/test/kotlin/B.kt"
	dir, start := repo(t, map[string]string{java: "class A {}\n", kt: "class B\n"})
	head := commit(t, dir, map[string]string{
		java: "class A {\n    @Ignore\n    @Test\n    public void a() {\n        Assumptions.assumeTrue(x);\n    }\n    void b() {\n        Assume.assumeThat(y, is(1));\n    }\n}\n",
		kt:   "class B {\n    @Ignore(\"later\")\n    @Test\n    fun c() {\n        Assumptions.assumeFalse(z)\n    }\n}\n",
	})
	got := added(t, dir, start, head)
	if len(got) != 5 {
		t.Fatalf("skips = %+v", got)
	}
	want := map[string]bool{"src/test/java/A.java:2": true, "src/test/java/A.java:5": true, "src/test/java/A.java:8": true,
		"mod/src/test/kotlin/B.kt:2": true, "mod/src/test/kotlin/B.kt:5": true}
	for _, s := range got {
		delete(want, s.File+":"+strconv.Itoa(s.Line))
	}
	if len(want) != 0 {
		t.Fatalf("missing %v in %+v", want, got)
	}
}

func TestJavaSkipsOutsideSrcTestAreIgnored(t *testing.T) {
	main := "app/src/main/java/Foo.java"
	dir, start := repo(t, map[string]string{main: "class Foo {}\n"})
	head := commit(t, dir, map[string]string{main: "class Foo {\n    @Disabled\n    @Ignore\n    void f() { Assume.assumeTrue(x); }\n}\n"})
	if got := added(t, dir, start, head); len(got) != 0 {
		t.Fatalf("skips = %+v, want none", got)
	}
}

func TestKotlinFunAndAssumeAreNamedClassMethod(t *testing.T) {
	kt := "src/test/kotlin/demo/CalcTest.kt"
	dir, start := repo(t, map[string]string{kt: "package demo\n"})
	head := commit(t, dir, map[string]string{kt: "package demo\n\nclass CalcTest {\n    @Test\n    fun adds() {\n        Assumptions.assumeTrue(ready, \"not ready\")\n    }\n\n    @Disabled(value = \"slow\")\n    @Test\n    fun subtracts() {\n    }\n}\n"})
	got := added(t, dir, start, head)
	if len(got) != 2 || got[0].Line != 6 || got[1].Line != 9 || got[1].Reason != "slow" {
		t.Fatalf("skips = %+v", got)
	}
	named := Name(got, []Skipped{{Name: "demo.CalcTest.adds()"}, {Name: "demo.CalcTest.subtracts()"}})
	if named[0].Test != "demo.CalcTest.adds()" || named[1].Test != "demo.CalcTest.subtracts()" {
		t.Fatalf("named = %+v", named)
	}
}

func TestJavaClassFallsBackToFileNameAndReturnIsNoMethod(t *testing.T) {
	f := "src/test/java/demo/WidgetTest.java"
	dir, start := repo(t, map[string]string{f: "package demo;\n"})
	// No class declaration among the added lines; "return helper(" is not a method.
	head := commit(t, dir, map[string]string{f: "package demo;\n    void check() {\n        return helper(\n            x);\n        Assume.assumeTrue(y);\n    }\n"})
	got := added(t, dir, start, head)
	if len(got) != 1 {
		t.Fatalf("skips = %+v", got)
	}
	named := Name(got, []Skipped{{Name: "demo.WidgetTest.check()"}, {Name: "demo.WidgetTest.helper()"}})
	if named[0].Test != "demo.WidgetTest.check()" {
		t.Fatalf("Test = %q", named[0].Test)
	}
}
