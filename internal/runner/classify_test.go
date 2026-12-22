package runner

import (
	"context"
	"strings"
	"testing"
)

// clsCase is one failed run of a runner: the JSON event lines it prints and the shell run
// after them.
type clsCase struct {
	name  string
	lines []string
	tail  string
	want  Status
}

func clsRunClaude(t *testing.T, lines []string, tail string) Result {
	t.Helper()
	bin, _, _ := fakeClaude(t, lines, tail)
	res, err := newClaude(bin).Run(context.Background(), baseReq(t))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func clsRunCodex(t *testing.T, lines []string, tail string) Result {
	t.Helper()
	f := codexWriteFake(t, codexFakeSpec{lines: lines, tail: tail})
	return codexRun(t, codexNew(f.bin), codexReq(t))
}

func clsRunOpencode(t *testing.T, lines []string, tail string) Result {
	t.Helper()
	f := writeFakeOpencode(t, "", lines, tail)
	return runOpencode(t, newTestOpencode(f.bin), opencodeReq(t))
}

func clsCheck(t *testing.T, run func(*testing.T, []string, string) Result, cases []clsCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			res := run(t, c.lines, c.tail)
			if res.Status != c.want {
				t.Fatalf("status = %q, want %q (error %q)", res.Status, c.want, res.Error)
			}
		})
	}
}

func clsClaudeResult(fields string) string {
	return `{"type":"result","subtype":"success","is_error":true,` + fields + `,"usage":{}}`
}

func TestClassifyAuditTextsAreOrdinaryErrors(t *testing.T) {
	t.Parallel()
	t.Run("opencode", func(t *testing.T) {
		t.Parallel()
		clsCheck(t, clsRunOpencode, []clsCase{
			{"author path", nil, "echo 'go vet: cannot parse internal/author/list.go' >&2; exit 1", StatusError},
			{"duration", nil, "echo 'make: build failed after 4290ms' >&2; exit 1", StatusError},
		})
	})
	t.Run("codex", func(t *testing.T) {
		t.Parallel()
		clsCheck(t, clsRunCodex, []clsCase{
			{"line number", nil, "echo 'goroutine 7: panic at worker.go:1429' >&2; exit 1", StatusError},
		})
	})
}

func TestClassifyTextMatchesWholeWordsOnly(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"cannot parse internal/author/list.go", "build failed after 4290ms", "panic at worker.go:1429",
		"line 401: boom", "took 1429ms", "auth", "author", "ratelimiter.go", "unauthorizedx",
	} {
		if isRateLimitText(s) || isAuthText(s) || isTransientText(s) {
			t.Errorf("%q classified: rate limit %v, auth %v, transient %v", s, isRateLimitText(s), isAuthText(s), isTransientText(s))
		}
	}
	for _, s := range []string{"HTTP 429", "status 429", "status: 429", "429 Too Many Requests", "Rate limit exceeded",
		"rate_limit_error", "You've hit your usage limit", "too many requests"} {
		if !isRateLimitText(s) {
			t.Errorf("%q not a rate limit", s)
		}
	}
	for _, s := range []string{"HTTP 401", "status 401", "Unauthorized", "Invalid API key provided", "authentication failed",
		"Failed to authenticate", "API Error: authentication_error"} {
		if !isAuthText(s) {
			t.Errorf("%q not an auth error", s)
		}
	}
	for _, s := range []string{"Request timed out", "Overloaded", "overloaded_error", "Internal Server Error"} {
		if !isTransientText(s) {
			t.Errorf("%q not transient", s)
		}
	}
	if isTransientText("go test: panic: test timed out after 10m0s; timeout") {
		t.Error("a test timeout is transient")
	}
}

func TestClassifyStructuredFieldsDecideBeforeText(t *testing.T) {
	t.Parallel()
	if st := classifyCodexError(apiError{Status: 401}, "rate limit"); st != StatusAuth {
		t.Errorf("codex: status 401 with rate limit text = %q, want auth", st)
	}
	if st, _ := classifyOpencodeError(apiError{Code: "rate_limit_exceeded"}, "Unauthorized"); st != StatusRateLimited {
		t.Errorf("opencode: rate limit code with auth text = %q, want rate limited", st)
	}
	res := clsRunClaude(t, []string{clsClaudeResult(`"api_error_status":503,"result":"Failed to authenticate"`)}, "")
	if res.Status != StatusTransient {
		t.Errorf("claude: status 503 with auth text = %q, want transient", res.Status)
	}
}

func TestClassifyClaudeFailedResultMentioningTimeoutIsNotTransient(t *testing.T) {
	t.Parallel()
	res := clsRunClaude(t, []string{clsClaudeResult(`"result":"go test failed: timeout waiting for the server in TestServe"`)}, "")
	if res.Status != StatusError {
		t.Fatalf("status = %q, want %q (error %q)", res.Status, StatusError, res.Error)
	}
	if !strings.Contains(res.Error, "timeout waiting") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestClassifyClaudeTruePositives(t *testing.T) {
	t.Parallel()
	clsCheck(t, clsRunClaude, []clsCase{
		{"rate limit status", []string{clsClaudeResult(`"api_error_status":429,"result":"x"`)}, "", StatusRateLimited},
		{"rate limit type", []string{clsClaudeResult(`"result":"API Error: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"x\"}}"`)}, "", StatusRateLimited},
		{"auth status", []string{clsClaudeResult(`"api_error_status":401,"result":"x"`)}, "", StatusAuth},
		{"auth type", []string{clsClaudeResult(`"result":"API Error: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"x\"}}"`)}, "", StatusAuth},
		{"auth unauthorized", []string{clsClaudeResult(`"result":"Unauthorized"`)}, "", StatusAuth},
		{"auth invalid api key", []string{clsClaudeResult(`"result":"Invalid API key · Please run /login"`)}, "", StatusAuth},
		{"auth 401 text", []string{clsClaudeResult(`"result":"API Error: HTTP 401"`)}, "", StatusAuth},
		{"transient type", []string{clsClaudeResult(`"result":"API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"x\"}}"`)}, "", StatusTransient},
		{"transient timed out", []string{clsClaudeResult(`"result":"API Error: Request timed out."`)}, "", StatusTransient},
		{"transient overloaded", []string{clsClaudeResult(`"result":"API Error: Overloaded"`)}, "", StatusTransient},
	})
}

func TestClassifyCodexTruePositives(t *testing.T) {
	t.Parallel()
	clsCheck(t, clsRunCodex, []clsCase{
		{"rate limit code", []string{`{"type":"turn.failed","error":{"message":"stream failed","code":"rate_limit_exceeded"}}`}, "exit 1", StatusRateLimited},
		{"rate limit status", []string{`{"type":"error","message":"stream failed","status":429}`}, "exit 1", StatusRateLimited},
		{"rate limit HTTP 429", nil, "echo 'request failed: HTTP 429' >&2; exit 1", StatusRateLimited},
		{"rate limit 429 Too Many Requests", nil, "echo '429 Too Many Requests' >&2; exit 1", StatusRateLimited},
		{"usage limit", []string{`{"type":"error","message":"You have hit your usage limit."}`}, "exit 1", StatusRateLimited},
		{"auth code", []string{`{"type":"turn.failed","error":{"message":"stream failed","code":"invalid_api_key"}}`}, "exit 1", StatusAuth},
		{"auth status", []string{`{"type":"error","message":"stream failed","status":401}`}, "exit 1", StatusAuth},
		{"auth unauthorized", nil, "echo 'unexpected status 401 Unauthorized' >&2; exit 1", StatusAuth},
		{"auth invalid api key", []string{`{"type":"error","message":"Invalid API key"}`}, "exit 1", StatusAuth},
		{"auth 401", []string{`{"type":"error","message":"request failed with status 401"}`}, "exit 1", StatusAuth},
	})
}

func TestClassifyOpencodeTruePositives(t *testing.T) {
	t.Parallel()
	clsCheck(t, clsRunOpencode, []clsCase{
		{"rate limit status", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"provider error","statusCode":429}}}`}, "exit 1", StatusRateLimited},
		{"rate limit code", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"provider error","responseBody":"{\"error\":{\"type\":\"rate_limit_error\"}}"}}}`}, "exit 1", StatusRateLimited},
		{"rate limit HTTP 429", nil, "echo 'provider returned HTTP 429' >&2; exit 1", StatusRateLimited},
		{"rate limit 429 Too Many Requests", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"429 Too Many Requests"}}}`}, "exit 1", StatusRateLimited},
		{"usage limit", []string{`{"type":"error","error":"usage limit reached"}`}, "exit 1", StatusRateLimited},
		{"auth status", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"provider error","statusCode":401}}}`}, "exit 1", StatusAuth},
		{"auth name", []string{`{"type":"error","error":{"name":"ProviderAuthError","data":{"message":"no credentials"}}}`}, "exit 1", StatusAuth},
		{"auth unauthorized", []string{`{"type":"error","error":"Unauthorized"}`}, "exit 1", StatusAuth},
		{"auth invalid api key", []string{`{"type":"error","error":"Invalid API key provided"}`}, "exit 1", StatusAuth},
		{"auth 401", nil, "echo 'provider returned HTTP 401' >&2; exit 1", StatusAuth},
	})
}

func TestClassifyOpencodeInsufficientQuotaIsNotALimit(t *testing.T) {
	t.Parallel()
	st, msg := classifyOpencodeError(apiError{Status: 429, Code: "insufficient_quota"}, "You exceeded your current quota")
	if st != StatusError || !strings.Contains(msg, "add credits") {
		t.Fatalf("status %q message %q, want error with a credits hint", st, msg)
	}
}

func TestClassifyHostFailureIsNotAnExpiredLogin(t *testing.T) {
	t.Parallel()
	clsCheck(t, clsRunCodex, []clsCase{
		{"keychain lookup", nil, "echo 'authentication failed: keychain lookup failed: No user exists for uid 501' >&2; exit 1", StatusError},
	})
}
