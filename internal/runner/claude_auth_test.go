package runner

import (
	"context"
	"strings"
	"testing"
)

func TestClaudeAuthFailureClassification(t *testing.T) {
	t.Parallel()
	const msg = "Failed to authenticate: this login has expired"
	failed := `{"type":"result","subtype":"success","is_error":true,"result":"` + msg + `","usage":{}}`
	tests := []struct {
		name    string
		lines   []string
		tail    string // shell run after the lines
		want    Status
		wantErr string
	}{
		{"result text", []string{failed}, "exit 1", StatusAuth, msg},
		{"errors list", []string{`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["` + msg + `"]}`}, "", StatusAuth, msg},
		{"api status 401", []string{`{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"invalid x-api-key"}`}, "", StatusAuth, "invalid x-api-key"},
		{"authentication_error", []string{`{"type":"result","subtype":"success","is_error":true,"result":"API Error: authentication_error"}`}, "", StatusAuth, "authentication_error"},
		{"stderr without result", nil, "echo '" + msg + "' >&2; exit 1", StatusAuth, msg},
		{"stderr with failed result", []string{`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["boom"]}`}, "echo '" + msg + "' >&2; exit 1", StatusAuth, msg},
		{"success mentioning it", []string{`{"type":"result","subtype":"success","is_error":false,"result":"fixed 'Failed to authenticate'","structured_output":{"word":"x"}}`}, "echo '" + msg + "' >&2", StatusOK, ""},
		{"other stderr", nil, "echo 'line 401: boom' >&2; exit 1", StatusError, "boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			bin, _, _ := fakeClaude(t, tt.lines, tt.tail)
			res, err := newClaude(bin).Run(context.Background(), baseReq(t))
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tt.want || !strings.Contains(res.Error, tt.wantErr) {
				t.Fatalf("status = %q, error %q; want %q containing %q", res.Status, res.Error, tt.want, tt.wantErr)
			}
		})
	}
}

func TestClaudeAuthHintNamesTheRunnersLoginCommand(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"claude":   "run `claude auth login`",
		"opencode": "run `opencode auth login`",
	} {
		if got := AuthHint(name); got != want {
			t.Errorf("AuthHint(%q) = %q, want %q", name, got, want)
		}
	}
}
