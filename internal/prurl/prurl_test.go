package prurl

import "testing"

func TestNumber(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, url, want string
	}{
		{"GitHub", "https://github.com/o/r/pull/1650", "1650"},
		{"Forgejo", "https://codeberg.org/o/r/pulls/12", "12"},
		{"Bitbucket", "https://bitbucket.org/o/r/pull-requests/7", "7"},
		{"query and fragment", "https://github.com/o/r/pull/1650?tab=files#diff-2", "1650"},
		{"empty", "", ""},
		{"non-numeric last element", "https://github.com/o/r/pull/12/files", ""},
		{"digits then letters", "https://github.com/o/r/pull/12a", ""},
		{"non-ASCII digits", "https://github.com/o/r/pull/١٢", ""},
		{"trailing slash", "https://github.com/o/r/pull/12/", ""},
		{"no path", "https://github.com", ""},
		{"digits only in the query", "https://github.com?pr=12", ""},
		{"unparsable", "https://[::1/pull/12", ""},
	} {
		if got := Number(c.url); got != c.want {
			t.Errorf("%s: Number(%q) = %q, want %q", c.name, c.url, got, c.want)
		}
	}
}
