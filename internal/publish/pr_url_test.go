package publish

import (
	"context"
	"testing"
)

// pruPublish publishes the fixture task with the given on_publish hook body.
func pruPublish(t *testing.T, body string) Result {
	t.Helper()
	o, _, _ := fixture(t)
	if body != "" {
		o.Cfg.OnPublish = hookScript(t, body)
	}
	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatalf("Publish = %v, want nil", err)
	}
	return res
}

func TestPublishResultCarriesHookPRURL(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, body, want string }{
		{"success", "echo opened https://example.test/pr/7.", "https://example.test/pr/7"},
		{"failing hook", "echo https://example.test/pr/8\nexit 3", ""},
		{"no url", "echo done", ""},
		{"no hook", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := pruPublish(t, c.body).PRURL; got != c.want {
				t.Errorf("PRURL = %q, want %q", got, c.want)
			}
		})
	}
}
