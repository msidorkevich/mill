package hook

import (
	"strings"
	"testing"
)

func TestStatusForgeFieldsDecode(t *testing.T) {
	for _, draft := range []bool{true, false} {
		for _, m := range []string{"mergeable", "conflicting", "unknown"} {
			doc := `{"schema":"mill/status@1","state":"success","draft":` + map[bool]string{true: "true", false: "false"}[draft] +
				`,"mergeable":"` + m + `","checks":[]}`
			st, err := ParseStatus([]byte(doc))
			if err != nil {
				t.Fatalf("draft %v mergeable %s: %v", draft, m, err)
			}
			if d, known := st.DraftKnown(); !known || d != draft {
				t.Errorf("DraftKnown = %v, %v; want %v, true", d, known, draft)
			}
			if got := st.ForgeMergeable(); got != m {
				t.Errorf("ForgeMergeable = %q, want %q", got, m)
			}
		}
	}
}

func TestStatusForgeFieldsMissingAreUnknown(t *testing.T) {
	st, err := ParseStatus([]byte(`{"schema":"mill/status@1","state":"success","checks":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if d, known := st.DraftKnown(); known || d {
		t.Errorf("DraftKnown = %v, %v; want false, false", d, known)
	}
	if got := st.ForgeMergeable(); got != "unknown" {
		t.Errorf("ForgeMergeable = %q, want unknown", got)
	}
}

func TestStatusRejectsUnknownMergeableValue(t *testing.T) {
	_, err := ParseStatus([]byte(`{"schema":"mill/status@1","state":"success","mergeable":"maybe","checks":[]}`))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"mergeable", `"maybe"`, "conflicting"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}
