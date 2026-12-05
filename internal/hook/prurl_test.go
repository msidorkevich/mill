package hook

import "testing"

func TestPRURLFindsLastURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"no link here", ""},
		{"see https://a.example/pull/1\nopened https://a.example/pull/2.\n", "https://a.example/pull/2"},
		{"PR: (https://a.example/pull/3), done", "https://a.example/pull/3"},
		{"http://x.example/p;", "http://x.example/p"},
	}
	for _, c := range cases {
		if got := PRURL(c.in); got != c.want {
			t.Errorf("PRURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
