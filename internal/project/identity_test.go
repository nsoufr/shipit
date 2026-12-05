package project

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIdentityFromWorktrees(t *testing.T) {
	workspace := t.TempDir()
	repo := filepath.Join(workspace, "main worktree")
	linked := filepath.Join(workspace, "linked worktree")
	other := filepath.Join(workspace, "independent repository")
	gitFixture(t, workspace, "init", "--quiet", "--template=", "--initial-branch=main", repo)
	gitFixture(t, workspace, "init", "--quiet", "--template=", other)
	gitFixture(t, repo, "-c", "user.name=Shipit Test", "-c", "user.email=shipit@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "--quiet", "--allow-empty", "-m", "Identity fixture")
	gitFixture(t, repo, "worktree", "add", "--quiet", "-b", "linked", linked)
	nested := filepath.Join(linked, "nested directory")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(workspace, "symlink with spaces")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workspace)
	trace := filepath.Join(workspace, "trace must not be created")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_TRACE", trace)
	t.Setenv("LC_ALL", "unsupported_fixture_locale")

	first, err := Discover(t.Context(), "main worktree")
	if err != nil {
		t.Fatal(err)
	}
	wantDir, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if first.CommonDir != wantDir || !first.ID.Valid() {
		t.Fatalf("identity = %+v; want valid ID and common dir %q", first, wantDir)
	}
	for _, path := range []string{linked, nested, link, link + "/.."} {
		got, err := Discover(t.Context(), path)
		if err != nil || got != first {
			t.Errorf("identity for %q = %+v, %v; want %+v", path, got, err, first)
		}
	}
	// A second repository with no commits still has its own identity.
	independent, err := Discover(t.Context(), other)
	if err != nil || independent.ID == first.ID || !independent.ID.Valid() {
		t.Fatalf("independent identity = %+v, %v; want a distinct valid ID", independent, err)
	}
	if _, err := os.Stat(trace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Git tracing wrote a file: %v", err)
	}
	t.Chdir(linked)
	current, err := Discover(t.Context(), "")
	if err != nil || current != first {
		t.Fatalf("current worktree identity = %+v, %v; want %+v", current, err, first)
	}
}

func TestSeparateGitDirectory(t *testing.T) {
	base := t.TempDir()
	common := filepath.Join(base, "separate .git\nwith spaces ")
	repo := filepath.Join(base, "worktree")
	gitFixture(t, base, "init", "--quiet", "--template=", "--separate-git-dir", common, repo)
	identity, err := Discover(t.Context(), repo)
	want, pathErr := filepath.EvalSymlinks(common)
	if err != nil || pathErr != nil || identity.CommonDir != want || !identity.ID.Valid() {
		t.Fatalf("separate Git directory = %+v, %v; want %q, fixture error %v", identity, err, want, pathErr)
	}
}

func TestIdentityRelativeToSymlinkedWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	physical := filepath.Join(root, "physical")
	logical := filepath.Join(root, "logical")
	current := filepath.Join(physical, "current")
	for _, dir := range []string{current, logical} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	physicalRepo := filepath.Join(physical, "repo")
	logicalRepo := filepath.Join(logical, "repo")
	for _, repo := range []string{physicalRepo, logicalRepo} {
		gitFixture(t, root, "init", "--quiet", "--template=", repo)
	}
	logicalCurrent := filepath.Join(logical, "current")
	if err := os.Symlink(current, logicalCurrent); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(logicalRepo, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(current, "linked child")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(logicalCurrent)
	t.Setenv("PWD", logicalCurrent) // A shell can retain the symlink in its logical working directory.
	for _, tc := range []struct{ relative, absolute string }{
		{relative: "../repo", absolute: physicalRepo},
		{relative: "linked child/..", absolute: logicalRepo},
	} {
		t.Run(tc.relative, func(t *testing.T) {
			want, err := Discover(t.Context(), tc.absolute)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Discover(t.Context(), tc.relative)
			if err != nil || got != want {
				t.Fatalf("relative identity = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

func TestIdentityWithRemovedWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Discover(t.Context(), ""); !errors.Is(err, ErrPath) {
		t.Fatalf("discover from removed directory = %v; want %v", err, ErrPath)
	}
}

func TestIdentityRejectsUnsearchableDirectoryBeforeParent(t *testing.T) {
	repo := t.TempDir()
	gitFixture(t, repo, "init", "--quiet", "--template=")
	const lockedName = "locked fixture directory"
	locked := filepath.Join(repo, lockedName)
	if err := os.Mkdir(locked, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(locked, 0700); err != nil {
			t.Error(err)
		}
	})
	t.Chdir(repo)
	for _, path := range []string{locked + "/..", lockedName + "/.."} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("fixture must deny lookup of %q: %v", path, err)
		}
		if got, err := Discover(t.Context(), path); got != (Identity{}) || err != ErrPath {
			t.Errorf("discovery of %q = %+v, %v; want empty identity and %v", path, got, err, ErrPath)
		}
	}
}

func TestIdentityFailures(t *testing.T) {
	root := t.TempDir()
	const secret = "fixture-secret-for-project"
	bare := filepath.Join(root, "bare repository")
	bad := filepath.Join(root, "broken repository")
	file := filepath.Join(root, secret)
	loop := filepath.Join(root, "loop")
	gitFixture(t, root, "init", "--quiet", "--template=", "--bare", bare)
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(bad, ".git")} {
		if err := os.WriteFile(path, []byte(secret), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name, path string
		ctx        context.Context
		want       error
	}{
		{name: "non repository", path: root, want: ErrNotRepository},
		{name: "bare repository", path: bare, want: ErrNotRepository},
		{name: "broken git metadata", path: bad, want: ErrGitDiscovery},
		{name: "missing path", path: file + "-missing", want: ErrPath},
		{name: "ordinary file", path: file, want: ErrPath},
		{name: "symlink loop", path: loop, want: ErrPath},
		{name: "canceled", path: root, ctx: canceled, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			_, err := Discover(ctx, tc.path)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("discovery error = %v, want safe %v", err, tc.want)
			}
		})
	}
}

func TestMissingGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := Discover(t.Context(), t.TempDir()); !errors.Is(err, ErrGitUnavailable) {
		t.Fatalf("discover with no Git executable = %v, want %v", err, ErrGitUnavailable)
	}
}

func TestRejectUnexpectedGitOutput(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	const secret = "unexpected-fixture-secret"
	for _, tc := range []struct {
		name, script string
		want         error
	}{
		{name: "unexpected status", script: "printf '%s\\n' '" + secret + "' '/absolute'", want: ErrGitDiscovery},
		{name: "relative common directory", script: "printf '%s\\n' true '" + secret + "'", want: ErrGitDiscovery},
		{name: "missing common directory", script: "printf '%s\\n' true '/" + secret + "'", want: ErrPath},
		{name: "other command failure", script: "printf '%s\\n' '" + secret + "' >&2; exit 1", want: ErrGitDiscovery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := Discover(t.Context(), root)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("discovery error = %v, want safe %v", err, tc.want)
			}
		})
	}
}

func TestValidIdentityKeys(t *testing.T) {
	valid := ID(strings.Repeat("0123456789abcdef", 4))
	if !valid.Valid() {
		t.Errorf("identity key %q is invalid", valid)
	}
	for _, id := range []ID{valid[:63], valid + "0", ID(strings.ToUpper(string(valid))), "x" + valid[1:]} {
		if id.Valid() {
			t.Errorf("malformed identity key %q is valid", id)
		}
	}
}

func gitFixture(t *testing.T, dir string, args ...string) {
	t.Helper()
	const time = "2026-01-02T03:04:05Z"
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_DATE="+time, "GIT_COMMITTER_DATE="+time)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}
