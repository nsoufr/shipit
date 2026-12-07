package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
)

func TestVerifyCurrentBuildDraft(t *testing.T) {
	repo := scm.Repository{Owner: "fixture", Name: "shipit", ID: 6}
	base := scm.PublicationRevision{Repository: repo, Branch: "main", SHA: strings.Repeat("a", 40)}
	head := scm.PublicationRevision{Repository: repo, Branch: "shipit/owned", SHA: strings.Repeat("b", 40)}
	subject := scm.PullRequest{Repository: repo, Number: 7}
	for _, scenario := range []string{"ready", "invalid", "no actor", "wrong repo", "wrong ref", "missing draft", "stale draft", "merge timestamp", "merge actor"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const prefix = "/repos/fixture/shipit"
				const repoJSON = `{"id":6,"full_name":"fixture/shipit"}`
				switch r.URL.Path {
				case "/user":
					if scenario == "no actor" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					fmt.Fprint(w, `{"id":17}`)
				case prefix:
					if scenario == "wrong repo" {
						fmt.Fprint(w, `{"id":66,"full_name":"fixture/shipit"}`)
						return
					}
					fmt.Fprint(w, repoJSON)
				case prefix + "/git/ref/heads/main", prefix + "/git/ref/heads/shipit/owned":
					ref := strings.TrimPrefix(r.URL.Path, prefix+"/git/ref/")
					sha := base.SHA
					if ref != "heads/main" && scenario != "wrong ref" {
						sha = head.SHA
					}
					fmt.Fprintf(w, `{"ref":%q,"object":{"sha":%q,"type":"commit"}}`, "refs/"+ref, sha)
				case prefix + "/pulls/7":
					if scenario == "missing draft" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					lifecycle := ""
					switch scenario {
					case "merge timestamp":
						lifecycle = `,"merged_at":"2026-09-01T12:00:00Z"`
					case "merge actor":
						lifecycle = `,"merged_by":{"id":17}`
					}
					fmt.Fprintf(w, `{"id":73,"number":7,"state":"open","draft":%t,"user":{"id":17},
"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"sha":%q,"ref":%q,"repo":%s}%s}`,
						scenario != "stale draft", head.SHA, head.Branch, repoJSON, base.SHA, base.Branch, repoJSON, lifecycle)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			p, err := NewPublisher(server.URL, 17, func() string { return "fixture-token" })
			if err != nil {
				t.Fatal(err)
			}
			configured := subject
			if scenario == "invalid" {
				configured.Number = 0
			}
			err = p.VerifyBuildDraft(context.Background(), configured, 73, head, base)
			if (err == nil) != (scenario == "ready") {
				t.Fatalf("draft verification = %v", err)
			}
			branch := base.Branch
			if scenario == "invalid" {
				branch = ""
			}
			got, err := p.BuildBase(context.Background(), repo, branch)
			want := scenario != "invalid" && scenario != "no actor" && scenario != "wrong repo"
			if (err == nil) != want || want && got != base.SHA {
				t.Fatalf("authenticated base = %q, %v", got, err)
			}
		})
	}
}
