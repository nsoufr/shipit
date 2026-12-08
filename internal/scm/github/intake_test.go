package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/scm"
)

func TestPRIntakeURL(t *testing.T) {
	got, ok := ParsePullURL("https://GITHUB.com/Local-Owner/Some_Repo.git/pull/41")
	if !ok || got != (scm.PullRequest{Repository: scm.Repository{Owner: "local-owner", Name: "some_repo.git"}, Number: 41}) {
		t.Fatalf("valid public pull did not normalize: %+v %v", got, ok)
	}
	for _, url := range []string{
		"https://github.com/a/../pull/1",
		"https://github.com/a/" + strings.Repeat("x", 101) + "/pull/1",
		"https://github.com/a/b/pull/" + strings.Repeat("9", 40),
		"https://github.com/a/b/pull/%31",
		"https://github.com/a/b/pull/1/",
		"https://github.com:443/a/b/pull/1",
		"https://github.com/a/b/pull/1#",
		"https://github.com/a/b/pull/1\x00",
	} {
		if _, ok := ParsePullURL(url); ok {
			t.Fatalf("accepted unsupported URL %q", url)
		}
	}
}

func TestPRIntakeBoundsAndBracketsProviderEvidence(t *testing.T) {
	for _, mode := range []string{"bounded", "body changed", "author changed", "lost opening", "lost closing", "wrong upstream", "closed", "missing fields"} {
		t.Run(mode, func(t *testing.T) {
			const token = "intake-fixture-token"
			repo := scm.Repository{Owner: "fixture", Name: "project", ID: 7}
			sha := strings.Repeat("a", 40)
			references := "Fixes #2. Closes https://github.com/FIXTURE/Project/issues/2. Resolves fixture/project#3. Fixes other/project#100. Closes #" +
				strings.Repeat("9", 30) + ". Fixes #4. Closes #5. Resolves #6. "
			body := references + strings.Repeat("é", scm.PullContextBodyBytes)
			var pulls atomic.Int32
			var issues atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("unexpected credentialed operation")
				}
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":8}`)
				case "/repos/fixture/project":
					if mode == "wrong upstream" {
						fmt.Fprint(w, `{"id":77,"full_name":"fixture/project"}`)
					} else {
						fmt.Fprint(w, `{"id":7,"full_name":"Fixture/Project"}`)
					}
				case "/repos/fixture/project/pulls/1":
					read := pulls.Add(1)
					if mode == "lost opening" || mode == "lost closing" && read == 2 {
						w.WriteHeader(404)
						return
					}
					text, author, state := body, "fixture-author", "open"
					if mode == "body changed" && read == 2 {
						text = "Edited while issues were read."
					}
					if mode == "author changed" && read == 2 {
						author = "another-writer"
					}
					if mode == "closed" {
						state = "closed"
					}
					fields := fmt.Sprintf(`,"title":%q,"body":%q,"user":{"id":25,"login":%q}`, token, text, author)
					if mode == "missing fields" {
						fields = ""
					}
					fmt.Fprintf(w, `{"id":31,"number":1,"state":%q,"head":{"ref":"feature","sha":%q,"repo":{"id":6,"full_name":"contributor/project"}},"base":{"ref":"main","sha":%q,"repo":{"id":7,"full_name":"fixture/project"}}%s}`, state, sha, sha, fields)
				case "/repos/fixture/project/issues/2":
					issues.Add(1)
					fmt.Fprintf(w, `{"id":78,"number":2,"title":"Issue specification","body":%q}`, strings.Repeat("é", scm.PullContextIssueBodyBytes))
				case "/repos/fixture/project/issues/3":
					issues.Add(1)
					w.WriteHeader(404)
				case "/repos/fixture/project/issues/4":
					issues.Add(1)
					fmt.Fprint(w, `{"id":79,"number":4,"title":"Another repository","body":"wrong","url":"https://evil.invalid/repos/fixture/project/issues/4"}`)
				case "/repos/fixture/project/issues/5":
					issues.Add(1)
					fmt.Fprint(w, `{"id":80,"number":5,"title":"Known issue","body":"Source evidence"}`)
				default:
					t.Errorf("unbounded or unsupported linked request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			publisher, err := NewPublisher(server.URL, 8, func() string { return token })
			if err != nil {
				t.Fatal(err)
			}
			seen, evidence, err := publisher.IntakePull(t.Context(), scm.PullRequest{Repository: repo, Number: 1})
			switch mode {
			case "bounded":
				if err != nil || seen.ID != 31 || pulls.Load() != 2 || issues.Load() != scm.PullContextIssueLimit ||
					evidence.Title != "" || evidence.Author == nil || len(evidence.Body) > scm.PullContextBodyBytes || !utf8.ValidString(evidence.Body) ||
					len(evidence.Issues) != 4 || evidence.Issues[0].ID != 78 || len(evidence.Issues[0].Body) != scm.PullContextIssueBodyBytes ||
					evidence.Issues[3].Body != "Source evidence" {
					t.Fatalf("bounds lost useful evidence or accessed an unsupported endpoint: %+v %v", evidence, err)
				}
				for _, want := range []string{"withheld", "PR description was truncated", "outside the bound repository", "unsupported issue number", "exceeded the issue limit"} {
					if !strings.Contains(strings.Join(evidence.Gaps, " "), want) {
						t.Fatalf("missing gap %q: %v", want, evidence.Gaps)
					}
				}
				for i, want := range []string{"truncated", "absent or inaccessible", "identity could not be verified"} {
					if !strings.Contains(evidence.Issues[i].Gap, want) {
						t.Fatalf("missing linked context gap %q: %+v", want, evidence.Issues[i])
					}
				}
			case "missing fields":
				if err != nil || len(evidence.Gaps) != 3 || len(evidence.Issues) != 0 || seen.ID != 31 {
					t.Fatalf("absent source not classified explicitly: seen=%+v evidence=%+v err=%v", seen, evidence, err)
				}
			default:
				var provider *scm.Error
				if !errors.As(err, &provider) || seen.ID != 0 || evidence.Body != "" {
					t.Fatalf("unstable or inaccessible pull certified: %+v %v", seen, err)
				}
			}
		})
	}
}

func TestPRIntakeBotAuthorEvidence(t *testing.T) {
	const token = "intake-fixture-token"
	reader := read{token: token}
	title, body := "Scoped change", "Scoped requirements"
	for _, tc := range []struct {
		name   string
		actor  scm.Actor
		retain bool
	}{
		{"known bot", scm.Actor{ID: 25, Login: "dependabot[bot]"}, true},
		{"maximum length", scm.Actor{ID: 25, Login: strings.Repeat("a", 95) + "[bot]"}, true},
		{"over limit", scm.Actor{ID: 25, Login: strings.Repeat("a", 96) + "[bot]"}, false},
		{"missing stem", scm.Actor{ID: 25, Login: "[bot]"}, false},
		{"unverified ID", scm.Actor{Login: "dependabot[bot]"}, false},
		{"withheld token", scm.Actor{ID: 25, Login: token + "[bot]"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := reader.pullContext(scm.Observation{Actor: &tc.actor, Title: &title, Body: &body}, route{})
			if !evidence.Valid() {
				t.Fatal("actor invalidated the rest of the context")
			}
			if tc.retain {
				if evidence.Author == nil || *evidence.Author != tc.actor || len(evidence.Gaps) != 0 {
					t.Fatalf("lost available provider identity: %+v", evidence)
				}
			} else if evidence.Author != nil || len(evidence.Gaps) != 1 || evidence.Gaps[0] != "PR author identity was unavailable." {
				t.Fatalf("unavailable provider identity was disclosed: %+v", evidence)
			}
		})
	}
}
