package jsondoc_test

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/jsondoc"
)

func check(t *testing.T, v any, want ...string) {
	t.Helper()
	got := jsondoc.Fields("s@1", v)
	for i := range want {
		want[i] = "s@1 " + want[i]
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Fields:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

func TestFieldsHonoursTags(t *testing.T) {
	type doc struct {
		Named    string  `json:"named"`
		Untagged int     // key is the Go name
		Skipped  string  `json:"-"`
		Dash     string  `json:"-,"` // key is "-"
		Quoted   int     `json:"quoted,string"`
		Flag     bool    `json:"flag"`
		Ratio    float64 `json:"ratio"`
		NoName   uint8   `json:",omitempty"`
		hidden   string
	}
	_ = doc{}.hidden
	check(t, doc{},
		".- string",
		".NoName number,omitempty",
		".Untagged number",
		".flag bool",
		".named string",
		".quoted string",
		".ratio number",
	)
}

func TestFieldsMarksOmitempty(t *testing.T) {
	type doc struct {
		A string            `json:"a,omitempty"`
		B []int             `json:"b,omitempty"`
		C map[string]string `json:"c,omitempty,string"`
	}
	check(t, doc{},
		".a string,omitempty",
		".b array,omitempty",
		".b[] number",
		".c map,omitempty",
		".c{} string",
	)
}

type Inner struct {
	In    string `json:"in"`
	Shade string `json:"shade"`
}

type PtrInner struct {
	P bool `json:"p"`
}

type inner struct {
	Low string `json:"low"`
}

func TestFieldsFlattensEmbeddedStructs(t *testing.T) {
	type doc struct {
		Inner
		*PtrInner
		inner
		Shade int   `json:"shade"` // shallower than Inner.Shade: wins
		Named Inner `json:"named"`
	}
	check(t, doc{},
		".in string",
		".low string",
		".named object",
		".named.in string",
		".named.shade string",
		".p bool",
		".shade number",
	)
}

func TestFieldsEmbeddedWithTagIsAnObject(t *testing.T) {
	type doc struct {
		Inner `json:"inner,omitempty"`
	}
	check(t, doc{},
		".inner object,omitempty",
		".inner.in string",
		".inner.shade string",
	)
}

func TestFieldsDereferencesPointers(t *testing.T) {
	type doc struct {
		S  *string   `json:"s"`
		PP **Inner   `json:"pp,omitempty"`
		L  []*string `json:"l"`
	}
	check(t, &doc{},
		".l array",
		".l[] string",
		".pp object,omitempty",
		".pp.in string",
		".pp.shade string",
		".s string",
	)
}

func TestFieldsListsSliceAndArrayElements(t *testing.T) {
	type doc struct {
		Items  []Inner    `json:"items"`
		Grid   [2][]int   `json:"grid"`
		Bytes  []byte     `json:"bytes"`
		Nested [][]string `json:"nested"`
	}
	check(t, doc{},
		".bytes string",
		".grid array",
		".grid[] array",
		".grid[][] number",
		".items array",
		".items[] object",
		".items[].in string",
		".items[].shade string",
		".nested array",
		".nested[] array",
		".nested[][] string",
	)
}

func TestFieldsListsMapValues(t *testing.T) {
	type doc struct {
		M  map[string]Inner `json:"m"`
		MS map[int][]bool   `json:"ms"`
	}
	check(t, doc{},
		".m map",
		".m{} object",
		".m{}.in string",
		".m{}.shade string",
		".ms map",
		".ms{} array",
		".ms{}[] bool",
	)
}

type quirk struct{}

func (quirk) MarshalJSON() ([]byte, error) { return []byte(`1`), nil }

type textual struct{ X int }

func (*textual) MarshalText() ([]byte, error) { return []byte("x"), nil }

func TestFieldsTreatsMarshalersAsLeaves(t *testing.T) {
	type doc struct {
		At      time.Time       `json:"at"`
		AtPtr   *time.Time      `json:"at_ptr,omitempty"`
		Raw     json.RawMessage `json:"raw"`
		Any     any             `json:"any"`
		Str     fmt.Stringer    `json:"str"`
		Quirk   quirk           `json:"quirk"`
		Text    textual         `json:"text"`
		Addr    netip.Addr      `json:"addr"`
		Dur     time.Duration   `json:"dur"`
		Unknown chan int        `json:"unknown"`
	}
	check(t, doc{},
		".addr string",
		".any raw",
		".at string",
		".at_ptr string,omitempty",
		".dur number",
		".quirk raw",
		".raw raw",
		".str raw",
		".text string",
		".unknown null",
	)
}

func TestFieldsListsRootSliceAndNil(t *testing.T) {
	check(t, []Inner{}, "[] object", "[].in string", "[].shade string")
	if got := jsondoc.Fields("s@1", nil); len(got) != 0 {
		t.Errorf("Fields(nil) = %q, want none", got)
	}
}

type Node struct {
	Name     string           `json:"name"`
	Children []Node           `json:"children"`
	Parent   *Node            `json:"parent,omitempty"`
	Index    map[string]*Node `json:"index"`
	Leaf     *Leaf            `json:"leaf"`
}

type Leaf struct {
	Back *Node `json:"back"`
}

func TestFieldsStopsAtARepeatedStructType(t *testing.T) {
	check(t, Node{},
		".children array",
		".children[] object",
		".index map",
		".index{} object",
		".leaf object",
		".leaf.back object",
		".name string",
		".parent object,omitempty",
	)
}

// fakeTB records failures instead of failing the real test.
type fakeTB struct {
	testing.TB
	failures []string
}

func (f *fakeTB) Helper() {}
func (f *fakeTB) Errorf(format string, args ...any) {
	f.failures = append(f.failures, fmt.Sprintf(format, args...))
}
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.failures = append(f.failures, fmt.Sprintf(format, args...))
}

const wantMessage = "JSON document field set changed: a changed field set needs a new @2 schema (keep @1 as is), " +
	"or, if the change is intentional and compatible, regenerate with go test -run TestJSONDocumentFields -update"

func TestCompareGoldenPassesOnAMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.golden")
	golden := []byte("s@1 .a string\ns@1 .b number\n")
	f := &fakeTB{TB: t}
	jsondoc.CompareGolden(f, path, golden, []string{"s@1 .a string", "s@1 .b number"}, false)
	if len(f.failures) != 0 {
		t.Errorf("failures = %q, want none", f.failures)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("golden file was written without update: %v", err)
	}
}

func TestCompareGoldenFailsWithDiffOnAMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.golden")
	golden := []byte("s@1 .a string\ns@1 .b number\n")
	f := &fakeTB{TB: t}
	jsondoc.CompareGolden(f, path, golden, []string{"s@1 .a string", "s@1 .c bool"}, false)
	if len(f.failures) != 1 {
		t.Fatalf("failures = %q, want one", f.failures)
	}
	msg := f.failures[0]
	for _, want := range []string{"- s@1 .b number", "+ s@1 .c bool", wantMessage} {
		if !strings.Contains(msg, want) {
			t.Errorf("failure %q does not contain %q", msg, want)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("golden file was written without update: %v", err)
	}
}

func TestCompareGoldenFailsWhenTheFileIsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.golden")
	f := &fakeTB{TB: t}
	jsondoc.CompareGolden(f, path, nil, []string{"s@1 .a string"}, false)
	if len(f.failures) != 1 || !strings.Contains(f.failures[0], wantMessage) {
		t.Errorf("failures = %q, want one with the @2/-update message", f.failures)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("golden file was written without update: %v", err)
	}
}

func TestCompareGoldenUpdateRewritesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "testdata", "g.golden")
	f := &fakeTB{TB: t}
	jsondoc.CompareGolden(f, path, nil, []string{"s@1 .a string", "s@1 .b bool"}, true)
	if len(f.failures) != 0 {
		t.Fatalf("failures = %q, want none", f.failures)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "s@1 .a string\ns@1 .b bool\n"; string(b) != want {
		t.Errorf("golden file = %q, want %q", b, want)
	}
	jsondoc.CompareGolden(f, path, b, []string{"s@1 .a string", "s@1 .b bool"}, false)
	if len(f.failures) != 0 {
		t.Errorf("failures after update = %q, want none", f.failures)
	}
}

func TestCompareGoldenUpdateDoesNotCompare(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.golden")
	f := &fakeTB{TB: t}
	jsondoc.CompareGolden(f, path, []byte("s@1 .old bool\n"), []string{"s@1 .a string"}, true)
	if len(f.failures) != 0 {
		t.Errorf("failures = %q, want none: update compares nothing", f.failures)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "s@1 .a string\n" {
		t.Errorf("golden file = %q, %v; want the current lines", b, err)
	}
}
