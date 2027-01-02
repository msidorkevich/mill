package hook

import (
	"strings"
	"testing"
)

func statusWithCheck(check string) []byte {
	return []byte(`{"schema":"mill/status@1","state":"pending","checks":[` + check + `]}`)
}

func TestStatusCancelledNoRunnerIsKept(t *testing.T) {
	t.Parallel()
	st, err := ParseStatus(statusWithCheck(`{"name":"ci","state":"pending","cancelled":"no-runner","summary":""}`))
	if err != nil {
		t.Fatalf("ParseStatus() error = %v, want none", err)
	}
	if len(st.Checks) != 1 {
		t.Fatalf("checks = %+v, want one check", st.Checks)
	}
	if got := st.Checks[0].Cancelled; got != "no-runner" {
		t.Errorf("cancelled = %q, want %q", got, "no-runner")
	}
	if got := st.Checks[0].State; got != "pending" {
		t.Errorf("state = %q, want %q", got, "pending")
	}
}

func TestStatusCancelledRunIsKept(t *testing.T) {
	t.Parallel()
	st, err := ParseStatus(statusWithCheck(`{"name":"ci","state":"pending","cancelled":"run","summary":""}`))
	if err != nil {
		t.Fatalf("ParseStatus() error = %v, want none", err)
	}
	if len(st.Checks) != 1 {
		t.Fatalf("checks = %+v, want one check", st.Checks)
	}
	if got := st.Checks[0].Cancelled; got != "run" {
		t.Errorf("cancelled = %q, want %q", got, "run")
	}
	if got := st.Checks[0].State; got != "pending" {
		t.Errorf("state = %q, want %q", got, "pending")
	}
}

func TestStatusCancelledRejectsOtherValues(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"superseded", "No-Runner", "Run", "none"} {
		_, err := ParseStatus(statusWithCheck(`{"name":"ci","state":"pending","cancelled":"` + value + `","summary":""}`))
		if err == nil {
			t.Errorf("cancelled %q: ParseStatus() error = nil, want an error", value)
			continue
		}
		if !strings.Contains(err.Error(), `"ci"`) || !strings.Contains(err.Error(), "[no-runner run]") {
			t.Errorf("cancelled %q: error = %q, want it to name the check and the allowed values %q", value, err, "[no-runner run]")
		}
	}
}

func TestStatusCancelledNeedsPendingState(t *testing.T) {
	t.Parallel()
	for _, cancelled := range []string{"no-runner", "run"} {
		for _, state := range []string{"failure", "success", "none"} {
			_, err := ParseStatus(statusWithCheck(`{"name":"ci","state":"` + state + `","cancelled":"` + cancelled + `","summary":""}`))
			if err == nil {
				t.Errorf("cancelled %q, state %q: ParseStatus() error = nil, want an error", cancelled, state)
				continue
			}
			if !strings.Contains(err.Error(), `"ci"`) || !strings.Contains(err.Error(), "pending") {
				t.Errorf("cancelled %q, state %q: error = %q, want it to name the check and %q", cancelled, state, err, "pending")
			}
		}
	}
}

func TestStatusWithoutCancelledParsesAsBefore(t *testing.T) {
	t.Parallel()
	st, err := ParseStatus(statusWithCheck(`{"name":"ci","state":"failure","summary":"tests failed"}`))
	if err != nil {
		t.Fatalf("ParseStatus() error = %v, want none", err)
	}
	if got := st.Checks[0].Cancelled; got != "" {
		t.Errorf("cancelled = %q, want empty", got)
	}
}
