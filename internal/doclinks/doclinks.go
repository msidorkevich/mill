// Package doclinks checks relative links and anchors in markdown files.
package doclinks

import (
	"fmt"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"strings"
)

// Problem describes one broken link.
type Problem struct {
	File   string
	Line   int
	Target string
	Reason string
}

func (p Problem) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", p.File, p.Line, p.Target, p.Reason)
}

var (
	linkRe    = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	headingRe = regexp.MustCompile(`^ {0,3}#{1,6}\s+(.*?)\s*#*\s*$`)
	fenceRe   = regexp.MustCompile("^ {0,3}(```+|~~~+)")
	idRe      = regexp.MustCompile(`<a\s+(?:id|name)="([^"]+)"`)
	codeSpan  = regexp.MustCompile("`[^`]*`")
)

// Slug converts heading text to a GitHub-style anchor (without duplicate suffix).
func Slug(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_':
			b.WriteRune(r)
		case r >= 128 || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if r < 128 || isLetterOrDigit(r) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func isLetterOrDigit(r rune) bool {
	return strings.ToLower(string(r)) != strings.ToUpper(string(r))
}

type link struct {
	line   int
	target string
}

// scan returns the heading slugs and inline links of a markdown document,
// ignoring fenced code blocks.
func scan(src string) (map[string]bool, []link) {
	anchors := map[string]bool{}
	counts := map[string]int{}
	var links []link
	fence := ""
	for i, line := range strings.Split(src, "\n") {
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			marker := m[1]
			if fence == "" {
				fence = marker[:1]
			} else if marker[:1] == fence {
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		for _, m := range idRe.FindAllStringSubmatch(line, -1) {
			anchors[strings.ToLower(m[1])] = true
		}
		if m := headingRe.FindStringSubmatch(line); m != nil {
			s := Slug(m[1])
			n := counts[s]
			counts[s]++
			if n > 0 {
				s = fmt.Sprintf("%s-%d", s, n)
			}
			anchors[s] = true
			continue
		}
		for _, m := range linkRe.FindAllStringSubmatch(codeSpan.ReplaceAllString(line, ""), -1) {
			links = append(links, link{i + 1, m[1]})
		}
	}
	return anchors, links
}

// CheckFile checks every relative link in the markdown file at path.
func CheckFile(path string) ([]Problem, error) {
	return checkLinks(path, os.ReadFile, os.Stat, func(file string) string {
		return filepath.Join(filepath.Dir(path), filepath.FromSlash(file))
	})
}

// CheckFS checks every relative link in the markdown file name of fsys. Links resolve inside
// fsys, so a link that leaves it is reported as a file that does not exist.
func CheckFS(fsys fs.FS, name string) ([]Problem, error) {
	read := func(n string) ([]byte, error) { return fs.ReadFile(fsys, n) }
	stat := func(n string) (fs.FileInfo, error) { return fs.Stat(fsys, n) }
	return checkLinks(name, read, stat, func(file string) string {
		return pathpkg.Join(pathpkg.Dir(name), file)
	})
}

// checkLinks checks the links of the markdown file path, reading files with read and stat and
// resolving a link's file part with resolve.
func checkLinks(path string, read func(string) ([]byte, error), stat func(string) (fs.FileInfo, error), resolve func(string) string) ([]Problem, error) {
	data, err := read(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w; check the path", path, err)
	}
	anchors, links := scan(string(data))
	cache := map[string]map[string]bool{path: anchors}
	var probs []Problem
	for _, l := range links {
		t := l.target
		lower := strings.ToLower(t)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
			continue
		}
		file, frag, _ := strings.Cut(t, "#")
		target := path
		if file != "" {
			target = resolve(file)
		}
		add := func(reason string) {
			probs = append(probs, Problem{File: path, Line: l.line, Target: t, Reason: reason})
		}
		st, err := stat(target)
		if err != nil {
			add("file does not exist")
			continue
		}
		if frag == "" {
			continue
		}
		if st.IsDir() || !strings.HasSuffix(strings.ToLower(target), ".md") {
			continue
		}
		a, ok := cache[target]
		if !ok {
			b, err := read(target)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w; check permissions", target, err)
			}
			a, _ = scan(string(b))
			cache[target] = a
		}
		if !a[strings.ToLower(frag)] {
			add("anchor #" + frag + " not found")
		}
	}
	return probs, nil
}
