package project

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRegisteredWorktreeFindsTheMainWorktreeFromAnywhere(t *testing.T) {
	workspace := t.TempDir()
	repo := filepath.Join(workspace, "main worktree")
	linked := filepath.Join(workspace, "linked worktree")
	gitFixture(t, workspace, "init", "--quiet", "--template=", repo)
	gitFixture(t, repo, "-c", "user.name=Shipit Test", "-c", "user.email=shipit@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "--quiet", "--allow-empty", "-m", "Registered fixture")
	gitFixture(t, repo, "worktree", "add", "--quiet", "--detach", linked)
	identity, err := Discover(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	// Neither the current directory nor an ambient repository matters.
	t.Chdir(t.TempDir())
	t.Setenv("GIT_DIR", filepath.Join(linked, ".git"))
	tree, err := RegisteredWorktree(t.Context(), identity)
	root, rootErr := filepath.EvalSymlinks(repo)
	if err != nil || rootErr != nil || tree.Root != root || tree.Identity != identity {
		t.Fatalf("registered worktree = %+v, %v; want %q", tree, err, root)
	}
	// Every listed worktree is offered; a subdirectory or another project
	// is no worktree of it.
	listed, err := ListedWorktrees(t.Context(), identity)
	linkedRoot, _ := filepath.EvalSymlinks(linked)
	if err != nil || len(listed) != 2 || listed[0] != root || listed[1] != linkedRoot {
		t.Fatalf("listed %q %v", listed, err)
	}
	if err := os.Mkdir(filepath.Join(linked, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWorktree(t.Context(), identity.ID, filepath.Join(linkedRoot, "sub")); !errors.Is(err, ErrNoWorktree) {
		t.Fatalf("subdirectory: %v", err)
	}
	if _, err := VerifyWorktree(t.Context(), commonDirID("/other"), linkedRoot); !errors.Is(err, ErrNoWorktree) {
		t.Fatalf("another project: %v", err)
	}
	if tree, err := VerifyWorktree(t.Context(), identity.ID, linkedRoot); err != nil || tree.Root != linkedRoot {
		t.Fatalf("linked worktree %+v %v", tree, err)
	}

	// A moved repository takes its common directory with it.
	if err := os.Rename(repo, repo+" moved"); err != nil {
		t.Fatal(err)
	}
	if _, err := RegisteredWorktree(t.Context(), identity); !errors.Is(err, ErrPath) {
		t.Fatalf("moved repository: %v", err)
	}
}

func TestRegisteredWorktreeSkipsBareAndReplacedTrees(t *testing.T) {
	workspace := t.TempDir()
	source, bare := filepath.Join(workspace, "source"), filepath.Join(workspace, "bare.git")
	gitFixture(t, workspace, "init", "--quiet", "--template=", source)
	gitFixture(t, source, "-c", "user.name=Shipit Test", "-c", "user.email=shipit@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "--quiet", "--allow-empty", "-m", "Bare fixture")
	gitFixture(t, workspace, "clone", "--quiet", "--bare", "--template=", source, bare)
	identity, err := Discover(t.Context(), bare)
	if err == nil {
		t.Fatalf("a bare repository is not a working tree: %+v", identity)
	}
	common, err := filepath.EvalSymlinks(bare)
	if err != nil {
		t.Fatal(err)
	}
	identity = Identity{ID: commonDirID(common), CommonDir: common}
	if _, err := RegisteredWorktree(t.Context(), identity); !errors.Is(err, ErrNoWorktree) {
		t.Fatalf("bare repository without worktrees: %v", err)
	}
	linked := filepath.Join(workspace, "linked")
	gitFixture(t, bare, "worktree", "add", "--quiet", "--detach", linked)
	tree, err := RegisteredWorktree(t.Context(), identity)
	root, rootErr := filepath.EvalSymlinks(linked)
	if err != nil || rootErr != nil || tree.Root != root {
		t.Fatalf("linked worktree of a bare repository = %+v, %v", tree, err)
	}
	// A listed tree replaced by another repository is not trusted.
	if err := os.RemoveAll(linked); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, workspace, "init", "--quiet", "--template=", linked)
	if _, err := RegisteredWorktree(t.Context(), identity); !errors.Is(err, ErrNoWorktree) {
		t.Fatalf("replaced worktree: %v", err)
	}
	// A directory that is not a Git directory fails discovery.
	plain := t.TempDir()
	plain, err = filepath.EvalSymlinks(plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RegisteredWorktree(t.Context(), Identity{ID: commonDirID(plain), CommonDir: plain}); !errors.Is(err, ErrNotRepository) && !errors.Is(err, ErrGitDiscovery) {
		t.Fatalf("plain directory: %v", err)
	}
}
