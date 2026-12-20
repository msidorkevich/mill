package runner

import (
	"context"
	"encoding/json"
	"testing"
)

func TestUnreachableClaudeResultClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, result string
		status       int
		want         Status
	}{
		{"dns", `API Error: Can't reach the API server (ENOTFOUND)`, 0, StatusUnreachable},
		{"sleep", `API Error: Your computer went to sleep mid-response`, 0, StatusUnreachable},
		{"rate limit wins", `API Error: 429 rate limit exceeded: ECONNRESET`, 429, StatusRateLimited},
		{"auth wins", `API Error: 401 Unauthorized: connection refused`, 401, StatusAuth},
		{"test name is not unreachable", `TestConnectionPool failed: timeout`, 0, StatusError},
		{"overload stays transient", `API Error: overloaded`, 0, StatusTransient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": true, "api_error_status": tc.status, "result": tc.result, "usage": map[string]any{}})
			bin, _, _ := fakeClaude(t, []string{string(b)}, "")
			res, _ := newClaude(bin).Run(context.Background(), baseReq(t))
			if res.Status != tc.want {
				t.Fatalf("status = %q, want %q (%+v)", res.Status, tc.want, res)
			}
		})
	}
}

func TestUnreachableCodexAndOpencodeClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		msg  string
		want Status
	}{
		{"connect ECONNREFUSED 127.0.0.1:443", StatusUnreachable},
		{"request failed: socket hang up", StatusUnreachable},
		{"fetch failed", StatusUnreachable},
		{"getaddrinfo EAI_AGAIN api.example.com", StatusUnreachable},
		{"429 too many requests, connection reset", StatusRateLimited},
		{"Unauthorized: ECONNRESET", StatusAuth},
		{"TestConnectionPool failed: timeout", StatusError},
	} {
		if st := classifyCodexError(apiError{}, tc.msg); st != tc.want {
			t.Errorf("codex %q = %q, want %q", tc.msg, st, tc.want)
		}
		if st, _ := classifyOpencodeError(apiError{}, tc.msg); st != tc.want {
			t.Errorf("opencode %q = %q, want %q", tc.msg, st, tc.want)
		}
	}
}

func TestUnreachableFakeStepEndsUnreachable(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{Error: "ENOTFOUND", Unreachable: true}}})
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: t.TempDir()})
	if err != nil || res.Status != StatusUnreachable || res.Error != "ENOTFOUND" {
		t.Fatalf("result = %+v, %v", res, err)
	}
}
