package scmsmoke

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
)

func TestSCMObservationSmoke(t *testing.T) {
	const (
		pull  = "/repos/fixture/shipit/pulls/7"
		head  = "a35fa3e8d4b3da3f3d056c59aee1c50f41390000"
		base  = "b35fa3e8d4b3da3f3d056c59aee1c50f41390000"
		merge = "c35fa3e8d4b3da3f3d056c59aee1c50f41390000"
		when  = "2026-01-02T03:04:05Z"
	)
	revision := "/repos/fixture/shipit/commits/" + head
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pull, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":73,"number":7,"state":"closed","draft":false,"merged":true,"merged_at":%q,"merge_commit_sha":%q,
			"head":{"sha":%q,"ref":"feature","repo":{"id":6,"full_name":"fixture/shipit"}},
			"base":{"sha":%q,"ref":"main","repo":{"id":6,"full_name":"fixture/shipit"}}}`, when, merge, head, base)
	})
	mux.HandleFunc("GET "+revision+"/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filter") != "all" {
			t.Error("expected all check runs filter")
		}
		fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":2,"head_sha":%q,"name":"unit","status":"completed","conclusion":"success"}]}`, head)
	})
	mux.HandleFunc("GET "+revision+"/status", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"total_count":0,"sha":%q,"state":"pending","statuses":[]}`, head)
	})
	mux.HandleFunc("GET "+pull+"/reviews", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `[{"id":9,"commit_id":%q,"state":"COMMENTED","body":"Fixture review","user":{"id":82,"login":"reviewer"}}]`, head)
	})
	for _, endpoint := range []string{pull + "/comments", "/repos/fixture/shipit/issues/7/comments"} {
		mux.HandleFunc("GET "+endpoint, func(w http.ResponseWriter, _ *http.Request) {
			if err := json.NewEncoder(w).Encode([]any{}); err != nil {
				t.Error(err)
			}
		})
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := github.New(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Observe(t.Context(), scm.PullRequest{
		Repository: scm.Repository{Owner: "fixture", Name: "shipit", ID: 6},
		Number:     7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Coherent || result.Head.SHA != head || result.Base.SHA != base ||
		result.Merge == nil || result.Merge.SHA == nil || *result.Merge.SHA != merge ||
		result.Merge.At == nil || result.Merge.At.Format(time.RFC3339) != when || result.TestMergeSHA != nil {
		t.Fatalf("unexpected merge or revision evidence: %+v", result)
	}
	if !result.Checks.Complete || len(result.Checks.Items) != 1 || result.Checks.Items[0].SHA != head ||
		!result.Statuses.Complete || len(result.Statuses.Items) != 0 || result.StatusState == nil || *result.StatusState != "pending" ||
		!result.Reviews.Complete || len(result.Reviews.Items) != 1 || result.Reviews.Items[0].Actor == nil ||
		result.Reviews.Items[0].Actor.Login != "reviewer" ||
		!result.Comments.Complete || !result.InlineComments.Complete {
		t.Fatalf("unexpected check, status or discussion evidence: %+v", result)
	}
	t.Log("GitHub adapter observed exact revisions, independent checks and statuses, discussion and actual merge through a synthetic HTTP server")
}
