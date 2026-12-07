package github_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
)

const (
	head     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	old      = "cccccccccccccccccccccccccccccccccccccccc"
	merge    = "dddddddddddddddddddddddddddddddddddddddd"
	pullPath = "/api/v3/repos/upstream/project/pulls/8"
)

var subject = scm.PullRequest{Repository: scm.Repository{Owner: "Upstream", Name: "Project"}, Number: 8}

func pr(headSHA string) map[string]any {
	return map[string]any{
		"id": 108, "number": 8, "state": "open", "draft": false, "title": "Changes", "body": "Summary",
		"merged": false, "mergeable": nil, "merge_commit_sha": merge,
		"head": map[string]any{"sha": headSHA, "ref": "change", "repo": map[string]any{"id": 34, "full_name": "Fork/project"}},
		"base": map[string]any{"sha": base, "ref": "main", "repo": map[string]any{"id": 21, "full_name": "Upstream/Project"}},
	}
}

func encode(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}

func TestForkObservation(t *testing.T) {
	var pulls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer fixture-token" ||
			r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" {
			t.Errorf("unexpected request method or auth/version header")
		}
		switch r.URL.Path {
		case pullPath:
			pulls++
			encode(t, w, pr(head))
		case "/api/v3/repos/upstream/project/commits/" + head + "/check-runs":
			if r.URL.Query().Get("filter") != "all" {
				t.Error("missing all check runs filter")
			}
			encode(t, w, map[string]any{"total_count": 1, "check_runs": []any{map[string]any{
				"id": 11, "name": "CI", "head_sha": head, "status": "completed", "conclusion": "failure", "pull_requests": []any{},
			}}})
		case "/api/v3/repos/fork/project/commits/" + head + "/check-runs":
			t.Error("fork-only check runs are outside the PR evidence scope")
			encode(t, w, map[string]any{"total_count": 1, "check_runs": []any{map[string]any{
				"id": 21, "name": "CI", "head_sha": head, "status": "completed", "conclusion": "success",
			}}})
		case "/api/v3/repos/upstream/project/commits/" + head + "/status":
			encode(t, w, map[string]any{"sha": head, "total_count": 1, "state": "pending", "statuses": []any{map[string]any{"id": 12, "context": "legacy", "state": "pending"}}})
		case pullPath + "/reviews":
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("Link", `<`+pullPath+`/reviews?page=2&per_page=100>; rel="next"`)
				encode(t, w, []any{map[string]any{"id": 13, "commit_id": old, "state": "APPROVED"}})
				return
			}
			encode(t, w, []any{map[string]any{"id": 14, "commit_id": head, "state": "DISMISSED"}})
		case "/api/v3/repos/upstream/project/issues/8/comments":
			encode(t, w, []any{map[string]any{"id": 15, "body": "Issue discussion", "issue_url": "http://" + r.Host + "/api/v3/repos/upstream/project/issues/8"}})
		case pullPath + "/comments":
			encode(t, w, []any{map[string]any{"id": 16, "body": "Inline discussion", "pull_request_url": "http://" + r.Host + pullPath, "commit_id": old}})
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := github.New(server.URL+"/api/v3", func() string { return "fixture-token" })
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Observe(t.Context(), subject)
	if err != nil {
		t.Fatal(err)
	}
	if pulls != 2 || !got.Coherent || got.Head.SHA != head || got.Base.SHA != base || got.Head.Repository == nil ||
		got.Head.Repository.Owner != "fork" || got.Mergeable != nil || got.TestMergeSHA == nil ||
		*got.TestMergeSHA != merge || got.Merge != nil {
		t.Fatalf("unexpected pull request observation %+v", got)
	}
	if got.CommitEvidenceRepository.ID != 21 || got.CommitEvidenceRepository.Owner != "upstream" ||
		!got.Checks.Complete || len(got.Checks.Items) != 1 || got.Checks.Items[0].Conclusion == nil ||
		*got.Checks.Items[0].Conclusion != "failure" || !got.Statuses.Complete || len(got.Statuses.Items) != 1 ||
		!got.Reviews.Complete || len(got.Reviews.Items) != 2 || got.Reviews.Items[0].CommitSHA == nil ||
		*got.Reviews.Items[0].CommitSHA != old || got.Reviews.Items[1].State != "DISMISSED" ||
		!got.Comments.Complete || len(got.Comments.Items) != 1 || !got.InlineComments.Complete ||
		len(got.InlineComments.Items) != 1 {
		t.Fatalf("unexpected evidence %+v", got)
	}
}

func TestSecretSafeErrors(t *testing.T) {
	for _, tt := range []struct {
		status int
		kind   scm.ErrorKind
	}{
		{http.StatusUnauthorized, scm.Authentication}, {http.StatusForbidden, scm.Permission},
		{http.StatusNotFound, scm.Unavailable}, {http.StatusTooManyRequests, scm.RateLimited},
		{http.StatusMovedPermanently, scm.Protocol}, {http.StatusInternalServerError, scm.Transport},
	} {
		t.Run(string(tt.kind), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "https://example.invalid/secret-token")
				w.WriteHeader(tt.status)
				encode(t, w, map[string]string{"message": "secret-token"})
			}))
			defer s.Close()
			client, err := github.New(s.URL, func() string { return "secret-token" })
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Observe(t.Context(), subject)
			var failure *scm.Error
			if !errors.As(err, &failure) || failure.Kind != tt.kind || strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("unexpected error %v", err)
			}
		})
	}
}
