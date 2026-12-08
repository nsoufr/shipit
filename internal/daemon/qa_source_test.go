package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestQASourceCitationRequiresTextBlob(t *testing.T) {
	fixture := newResourceFixture(t)
	git := buildGit{dir: fixture.repo}
	for _, tc := range []struct {
		name    string
		content string
		line    int
		exists  bool
	}{
		{name: "UTF-8 CRLF and tab", content: "title\r\n\tcafé 日本語\r\n", line: 2, exists: true},
		{name: "blank text line", content: "title\n \t\r\n", line: 2},
		{name: "out of range", content: "title", line: 2},
		{name: "invalid UTF-8", content: "title\n\xff", line: 2},
		{name: "NUL in another line", content: "title\n\x00trailer", line: 1},
		{name: "ASCII control", content: "title\x1b", line: 1},
		{name: "Unicode control", content: "title\u0085", line: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "citation.data"
			check(t, os.WriteFile(filepath.Join(fixture.repo, path), []byte(tc.content), 0600))
			fixtureGit(t, fixture.repo, "add", path)
			fixtureGit(t, fixture.repo, "commit", "-m", tc.name)
			head := fixtureGit(t, fixture.repo, "rev-parse", "HEAD")
			source := qaSource{Path: path, Line: tc.line}
			if got := git.qaSourceExists(t.Context(), head, source); got != tc.exists {
				t.Fatalf("qaSourceExists(%s:%d) = %v, want %v", path, tc.line, got, tc.exists)
			}
		})
	}
}
