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

func TestPRNumberReadsGitHubAndBitbucketURLs(t *testing.T) {
	for url, want := range map[string]int{
		"https://github.com/o/r/pull/12":                         12,
		"https://bitbucket.org/o/r/pull-requests/7/overview":     7,
		"https://bitbucket.org/o/r/pullrequests/8":               8,
		"https://git.example.com/projects/P/pull-requests/9?x=1": 9,
		"https://github.com/o/r/issues/3":                        0,
		"":                                                       0,
	} {
		if got := PRNumber(url); got != want {
			t.Errorf("PRNumber(%q) = %d, want %d", url, got, want)
		}
	}
}
