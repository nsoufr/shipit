package scm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRepositoryIdentity(t *testing.T) {
	good := Repository{Owner: "the-org", Name: "the_repo.go", ID: 42}
	if !good.ValidPublicationRepository() {
		t.Fatal("valid repository rejected")
	}
	for name, change := range map[string]func(*Repository){
		"no stable ID":     func(r *Repository) { r.ID = 0 },
		"negative ID":      func(r *Repository) { r.ID = -1 },
		"no owner":         func(r *Repository) { r.Owner = "" },
		"no name":          func(r *Repository) { r.Name = "" },
		"uppercase owner":  func(r *Repository) { r.Owner = "The-Org" },
		"path in name":     func(r *Repository) { r.Name = "the/repo" },
		"long owner":       func(r *Repository) { r.Owner = strings.Repeat("a", 101) },
		"owner is dot":     func(r *Repository) { r.Owner = "." },
		"owner traversal":  func(r *Repository) { r.Owner = ".." },
		"name is dot":      func(r *Repository) { r.Name = "." },
		"name traversal":   func(r *Repository) { r.Name = ".." },
		"trailing newline": func(r *Repository) { r.Name = "the-repo\n" },
	} {
		bad := good
		change(&bad)
		if bad.ValidPublicationRepository() {
			t.Errorf("%s: invalid repository %+v accepted", name, bad)
		}
	}
}

func TestValidBranch(t *testing.T) {
	for _, branch := range []string{"main", "feature/ação", "a.b", strings.Repeat("b", 255)} {
		if !ValidBranch(branch) {
			t.Errorf("valid branch %q rejected", branch)
		}
	}
	for _, branch := range []string{"", "@", strings.Repeat("b", 256), "\xff", "-topic", "refs/heads/topic", "topic.", "a..b",
		"a@{b", "bad branch", "topic:foo", "topic\\foo", "topic\x7f", "a//b", "/topic", "topic/", "topic/.hidden", "topic.lock"} {
		if ValidBranch(branch) {
			t.Errorf("invalid branch %q accepted", branch)
		}
	}
}

// Stored records hold these values, so their JSON form cannot change.
func TestStoredRecordEncoding(t *testing.T) {
	repo := Repository{Owner: "org", Name: "repo", ID: 42}
	revision := PublicationRevision{Repository: repo, Branch: "topic", SHA: "abc"}
	const repoJSON = `{"owner":"org","name":"repo","id":42}`
	const revisionJSON = `{"Repository":` + repoJSON + `,"Branch":"topic","SHA":"abc"}`
	const pullJSON = `{"Repository":` + repoJSON + `,"Number":7}`
	const receiptJSON = `{"Pull":` + pullJSON + `,"PullID":73,"ObjectID":74,"AuthorID":5,"Head":` + revisionJSON + `,"Base":` + revisionJSON +
		`,"Review":"APPROVED","Evidence":"create response"}`
	receipt := PublicationReceipt{
		Pull: PullRequest{Repository: repo, Number: 7}, PullID: 73, ObjectID: 74, AuthorID: 5,
		Head: revision, Base: revision, Review: "APPROVED", Evidence: "create response",
	}
	for want, value := range map[string]any{
		repoJSON:     repo,
		revisionJSON: revision,
		pullJSON:     PullRequest{Repository: repo, Number: 7},
		receiptJSON:  receipt,
		`{"ID":"run","Status":"confirmed","Receipt":` + receiptJSON + `}`: PublicationResult{ID: "run", Status: "confirmed", Receipt: receipt},
	} {
		got, err := json.Marshal(value)
		if err != nil || string(got) != want {
			t.Errorf("encoded %T as %s, %v; want %s", value, got, err, want)
		}
	}
}
