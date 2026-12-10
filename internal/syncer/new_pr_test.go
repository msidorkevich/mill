package syncer

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// snpRecordPublishRun records a successful on_publish hook run of g1/b that printed url.
func snpRecordPublishRun(t *testing.T, o Options, url string) {
	t.Helper()
	data := store.HookRunData{Event: hook.EventPublish, Command: "echo", OutputTail: url + "\n"}
	if err := o.Store.RecordHookRun(context.Background(), "g1", "g1/b", data); err != nil {
		t.Fatal(err)
	}
}

// snpSync runs sync on the published stack and returns g1/b's republished entry and the output.
func snpSync(t *testing.T, o Options) (Republished, string) {
	t.Helper()
	var out bytes.Buffer
	o.Out = &out
	res, err := Sync(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Republished) != 1 || res.Republished[0].TaskID != "g1/b" {
		t.Fatalf("result = %+v\n%s", res, out.String())
	}
	return res.Republished[0], out.String()
}

func TestSyncRepublishReportsNewPullRequest(t *testing.T) {
	t.Parallel()
	o, _ := publishedStack(t)
	snpRecordPublishRun(t, o, "https://example.test/pr/1")
	o.Cfg.OnUpdate = "echo https://example.test/pr/2"
	rp, out := snpSync(t, o)
	if rp.PRURL != "https://example.test/pr/2" || rp.PrevPRURL != "https://example.test/pr/1" {
		t.Errorf("republished = %+v, want pr_url pr/2 and prev_pr_url pr/1", rp)
	}
	want := "; the hook opened a new pull request https://example.test/pr/2 (was https://example.test/pr/1)\n"
	if !strings.Contains(out, "g1/b: republished ") || !strings.Contains(out, want) {
		t.Errorf("output does not name the new pull request:\n%s", out)
	}
}

func TestSyncRepublishSamePullRequestKeepsPlainLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		recorded string
	}{
		{"unchanged", "https://example.test/pr/1"},
		{"none recorded", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, _ := publishedStack(t)
			if c.recorded != "" {
				snpRecordPublishRun(t, o, c.recorded)
			}
			o.Cfg.OnUpdate = "echo https://example.test/pr/1"
			rp, out := snpSync(t, o)
			if rp.PRURL != "" || rp.PrevPRURL != "" {
				t.Errorf("republished = %+v, want no pull request URLs", rp)
			}
			if strings.Contains(out, "new pull request") || !strings.Contains(out, "g1/b: republished ") {
				t.Errorf("output is not the plain republished line:\n%s", out)
			}
		})
	}
}
