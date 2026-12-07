package tracking

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func onboardingGitSource(t *testing.T, root string) project.Identity {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", root)
	cmd.Env = project.GitEnvironment(cmd.Environ())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, output)
	}
	identity, err := project.Discover(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	return identity
}

func TestOnboardingRepositoryCASAndReopen(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	identity := onboardingGitSource(t, repo)
	dbFile := filepath.Join(root, "shipit.db")
	db := openFixture(t, dbFile)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	local := NewLocal(db, func() time.Time { return at })
	start := createProject(t, local, identity.ID)
	if _, err := local.GetProjectRepository(identity.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy record unexpectedly had a source: %v", err)
	}

	gated := make(chan struct{}, 2)
	release := make(chan struct{})
	contended := NewLocal(db, func() time.Time {
		gated <- struct{}{}
		<-release
		return at
	})
	var results [2]ProjectRepository
	var errs [2]error
	var requests sync.WaitGroup
	for i := range results {
		requests.Go(func() {
			results[i], errs[i] = contended.EnsureProjectRepository(identity)
		})
	}
	<-gated
	<-gated
	close(release)
	requests.Wait()
	expected := ProjectRepository{ProjectID: identity.ID, CommonDir: identity.CommonDir}
	if errs[0] != nil || errs[1] != nil || results[0] != expected || results[1] != expected {
		t.Fatalf("contended binding: %+v, %v", results, errs)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openFixture(t, dbFile)
	local = NewLocal(db, func() time.Time { return at })
	if restored, err := local.GetProjectRepository(identity.ID); err != nil || restored != expected {
		t.Fatalf("reopen lost repository binding: %+v %v", restored, err)
	}
	if got, err := local.GetProject(identity.ID); err != nil || got != start {
		t.Fatalf("binding changed project metadata: %+v %v", got, err)
	}
	if err := os.Rename(repo, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if _, err := local.EnsureProjectRepository(identity); !errors.Is(err, ErrInvalid) || identity.VerifyCommonDir() {
		t.Fatalf("missing original source was silently adopted: %v", err)
	}
	if got, err := local.GetProjectRepository(identity.ID); err != nil || got != expected {
		t.Fatalf("unavailable source should remain inspectable: %+v %v", got, err)
	}
}

func TestOnboardingRepositoryRejectsStorageAndIdentityConflicts(t *testing.T) {
	root := t.TempDir()
	identity := onboardingGitSource(t, filepath.Join(root, "repo"))
	db := openFixture(t, filepath.Join(root, "shipit.db"))
	local := NewLocal(db, nil)
	if _, err := local.GetProjectRepository(identity.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read binding for nonexistent project: %v", err)
	}
	if _, err := local.EnsureProjectRepository(identity); !errors.Is(err, ErrNotFound) {
		t.Fatalf("write binding for nonexistent project: %v", err)
	}
	createProject(t, local, identity.ID)
	brokenClock := NewLocal(db, func() time.Time { return time.Time{} })
	if _, err := brokenClock.EnsureProjectRepository(identity); !errors.Is(err, ErrInvalid) {
		t.Fatalf("successful binding from failed transaction: %v", err)
	}
	if _, err := local.GetProjectRepository(identity.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed transaction published a binding: %v", err)
	}
	foreign := []byte("/unrelated")
	if err := db.Write([]store.Change{{Namespace: projectRepositoryNamespace, Key: string(identity.ID), Value: foreign}},
		[]store.NewEvent{{Namespace: "onboarding.test"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := local.EnsureProjectRepository(identity); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("conflicting association did not fail: %v", err)
	}
	if after, err := db.Get(projectRepositoryNamespace, string(identity.ID)); err != nil || !bytes.Equal(after, foreign) {
		t.Fatalf("conflicting association was overwritten: %q %v", after, err)
	}

	invalid := project.Identity{ID: identity.ID, CommonDir: identity.CommonDir + string([]byte{0xff})}
	if _, err := local.EnsureProjectRepository(invalid); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unrepresentable source was serialized: %v", err)
	}
	if _, err := local.GetProjectRepository(project.ID(strings.Repeat("b", 64))); !errors.Is(err, ErrNotFound) {
		t.Fatalf("source lookup leaked a different project: %v", err)
	}
}
