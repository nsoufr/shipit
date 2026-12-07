package scmsmoke

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

func TestSCMPublicationSmoke(t *testing.T) {
	const (
		pull  = "/repos/fixture/shipit/pulls/7"
		issue = "/repos/fixture/shipit/issues/7"
	)
	gitDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = gitDir
		const timestamp = "2026-01-02T03:04:05Z"
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_DATE="+timestamp, "GIT_COMMITTER_DATE="+timestamp)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("synthetic Git %v: %v: %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	runGit("init", "--quiet", "--template=", "--initial-branch=feature")
	runGit("-c", "user.name=Shipit Smoke", "-c", "user.email=shipit@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "Synthetic publication revision")
	head := runGit("rev-parse", "--verify", "HEAD")
	identity, err := project.Discover(t.Context(), gitDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := scm.Repository{Owner: "fixture", Name: "shipit", ID: 6}
	mux := http.NewServeMux()
	var lock sync.Mutex
	var postCount int
	var report map[string]any
	var origin string
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":17}`)
	})
	mux.HandleFunc("GET "+pull, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":73,"number":7,"state":"open","draft":true,
			"head":{"sha":%q,"ref":"feature","repo":{"id":6,"full_name":"fixture/shipit"}},
			"base":{"sha":%q,"ref":"main","repo":{"id":6,"full_name":"fixture/shipit"}}}`, head, strings.Repeat("b", 40))
	})
	mux.HandleFunc("POST "+issue+"/comments", func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		postCount++
		var request struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic" ||
			!strings.Contains(request.Body, head) || !strings.Contains(request.Body, "Independent fixture report") {
			t.Errorf("lost report scope: %q", request.Body)
		}
		report = map[string]any{
			"id": 81, "user": map[string]int{"id": 17},
			"body": request.Body, "issue_url": origin + issue,
		}
		// The fixture commits the comment but drops the acknowledgement.
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	mux.HandleFunc("GET "+issue+"/comments", func(w http.ResponseWriter, _ *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		if err := json.NewEncoder(w).Encode([]any{report}); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	origin = server.URL
	provider, err := github.NewPublisher(server.URL, 17, func() string { return "synthetic" })
	if err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(t.TempDir(), "shipit.db")
	db, err := store.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	intent := scm.Publication{
		ID: "validation-report", Project: identity.ID, Kind: scm.PublishReport,
		Pull: scm.PullRequest{Repository: repo, Number: 7}, PullID: 73,
		Head: scm.PublicationRevision{Repository: repo, Branch: "feature", SHA: head},
		Body: "Independent fixture report",
	}
	first, err := publication.New(db, provider).Publish(t.Context(), intent)
	if !errors.Is(err, publication.ErrUncertain) || first.Status != publication.Uncertain {
		t.Fatalf("lost acknowledgement: %+v, %v", first, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reopened := publication.New(db, provider)
	replay, err := reopened.Publish(t.Context(), intent)
	if !errors.Is(err, publication.ErrUncertain) || replay != first {
		t.Fatalf("uncertain replay: %+v, %v", replay, err)
	}
	confirmed, err := reopened.Reconcile(t.Context(), intent)
	if err != nil || confirmed.Status != publication.Confirmed ||
		confirmed.Receipt.ObjectID != 81 || confirmed.Receipt.Head.SHA != head ||
		confirmed.Receipt.Evidence != scm.ListedPublication {
		t.Fatalf("reconcile committed report: %+v, %v", confirmed, err)
	}
	replay, err = reopened.Publish(t.Context(), intent)
	lock.Lock()
	defer lock.Unlock()
	if err != nil || replay != confirmed || postCount != 1 {
		t.Fatalf("confirmed replay: %+v, %v, POST requests=%d", replay, err, postCount)
	}
	t.Log("one report at a temporary Git revision survived a lost response and real bbolt reopen, and reconciled without another POST")
}
