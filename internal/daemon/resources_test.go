package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestOwnedResourcesSmoke(t *testing.T) {
	f := newResourceFixture(t)
	first, second := f.run(t, "first"), f.run(t, "second")
	path := filepath.Join(f.repo, "payload")
	resourceOK(t, os.WriteFile(path, []byte("staged original checkout\n"), 0600))
	fixtureGit(t, f.repo, "add", "payload")
	beforeStatus := fixtureGit(t, f.repo, "status", "--porcelain=v1")
	beforeRefs := fixtureGit(t, f.repo, "show-ref")
	beforeIndex, err := os.ReadFile(filepath.Join(f.repo, ".git", "index"))
	resourceOK(t, err)
	shared := []string{"tcp:8080", "db:fixture"}
	bundle, err := f.resources.Acquire(t.Context(), f.owner, first.ID, f.repo, f.commit, shared)
	resourceOK(t, err)
	if bundle.State != tracking.ResourcesReady || bundle.ProjectID != f.owner || bundle.RunID != first.ID ||
		bundle.Namespace == "" || !slices.Equal(bundle.Shared, []string{"db:fixture", "tcp:8080"}) ||
		!strings.HasPrefix(bundle.Worktree, f.data+"/") || !strings.HasPrefix(bundle.Directory, f.data+"/") || bundle.Directory == bundle.Worktree {
		t.Fatalf("unexpected ready bundle: %+v", bundle)
	}
	for _, path := range []string{bundle.Worktree, bundle.Directory} {
		info, err := os.Stat(path)
		resourceOK(t, err)
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", path)
		}
	}
	identity, err := project.Discover(t.Context(), bundle.Worktree)
	resourceOK(t, err)
	if identity.ID != f.owner || fixtureGit(t, bundle.Worktree, "rev-parse", "HEAD") != f.commit {
		t.Fatalf("workspace is outside the pinned project/commit: %+v", identity)
	}
	content, err := os.ReadFile(filepath.Join(bundle.Worktree, "payload"))
	resourceOK(t, err)
	if string(content) != "committed payload\n" || fixtureGit(t, bundle.Worktree, "status", "--porcelain=v1") != "" {
		t.Fatalf("workspace did not contain a clean checkout: %q", content)
	}
	_, err = f.resources.Acquire(t.Context(), f.owner, second.ID, f.repo, f.commit, []string{"db:fixture", "db:unclaimed"})
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.resources.Get(f.owner, second.ID)
	resourceError(t, err, tracking.ErrNotFound)

	f.reopen(t)
	if stored, err := f.resources.Get(f.owner, first.ID); err != nil || stored.Worktree != bundle.Worktree || stored.State != bundle.State {
		t.Fatalf("durable workspace missing after reopen: %+v, %v", stored, err)
	}
	result, err := f.resources.Release(t.Context(), f.owner, first.ID)
	resourceOK(t, err)
	if result.State != tracking.ResourcesReleased {
		t.Fatalf("release state = %+v", result)
	}
	for _, path := range []string{bundle.Worktree, bundle.Directory} {
		_, err := os.Stat(path)
		resourceError(t, err, os.ErrNotExist)
	}
	next, err := f.resources.Acquire(t.Context(), f.owner, second.ID, f.repo, f.commit, shared)
	resourceOK(t, err)
	if bundle.Worktree == next.Worktree || bundle.Directory == next.Directory || bundle.Namespace == next.Namespace {
		t.Fatalf("two runs shared an isolated workspace: %+v and %+v", bundle, next)
	}
	_, err = f.resources.Release(t.Context(), f.owner, first.ID)
	resourceOK(t, err)
	third := f.run(t, "third")
	_, err = f.resources.Acquire(t.Context(), f.owner, third.ID, f.repo, f.commit, shared)
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.resources.Release(t.Context(), f.owner, second.ID)
	resourceOK(t, err)
	afterIndex, err := os.ReadFile(filepath.Join(f.repo, ".git", "index"))
	resourceOK(t, err)
	if !slices.Equal(beforeIndex, afterIndex) || beforeStatus != fixtureGit(t, f.repo, "status", "--porcelain=v1") ||
		beforeRefs != fixtureGit(t, f.repo, "show-ref") {
		t.Fatal("the checkout, original index, or branch refs changed")
	}
	rows, err := f.db.Events(0, 100)
	resourceOK(t, err)
	var events int
	for _, row := range rows {
		if row.Namespace == "execution.resources" {
			events++
		}
	}
	if events != 8 {
		t.Fatalf("expected four resource transitions per acquired run, got %d", events)
	}
	t.Log("real detached Git worktrees and durable bbolt leases survived reopen, blocked conflicting runs, and preserved the original checkout, index and refs")
}

func TestWorkspacePreservesFilesWithIgnoreCaseConfigured(t *testing.T) {
	f := newResourceFixture(t)
	run, successor := f.run(t, "preserve workspace content"), f.run(t, "competing lease")
	lease := []string{"db:case"}
	fixtureGit(t, f.repo, "config", "core.ignoreCase", "true")
	owned, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, lease)
	resourceOK(t, err)
	tracked := filepath.Join(owned.Worktree, "payload")
	path := filepath.Join(owned.Worktree, "PAYLOAD")
	if _, err := os.Lstat(path); err == nil {
		// On a case-insensitive volume the alternate name aliases the tracked file.
		path = tracked
	} else {
		resourceError(t, err, os.ErrNotExist)
	}
	const contents = "user-authored payload\n"
	resourceOK(t, os.WriteFile(path, []byte(contents), 0600))
	result, err := f.resources.Release(t.Context(), f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	if result.State != tracking.ResourcesReady {
		t.Fatalf("blocked release returned %s", result.State)
	}
	remaining, err := os.ReadFile(path)
	resourceOK(t, err)
	if string(remaining) != contents {
		t.Fatalf("release changed user content to %q", remaining)
	}
	if path != tracked {
		original, err := os.ReadFile(tracked)
		resourceOK(t, err)
		if string(original) != "committed payload\n" {
			t.Fatalf("release changed tracked content to %q", original)
		}
	}
	f.reopen(t)
	stored, err := f.resources.Get(f.owner, run.ID)
	resourceOK(t, err)
	if stored.State != tracking.ResourcesReady || !slices.Equal(stored.Shared, lease) {
		t.Fatalf("blocked release changed durable ownership: %+v", stored)
	}
	_, err = f.resources.Acquire(t.Context(), f.owner, successor.ID, f.repo, f.commit, lease)
	resourceError(t, err, tracking.ErrConflict)
	if got := fixtureGit(t, f.repo, "config", "core.ignoreCase"); got != "true" {
		t.Fatalf("repository configuration changed to %q", got)
	}
}

func TestWorkspaceRejectsSourceBelowDataDir(t *testing.T) {
	for _, placement := range []string{"workspace base", "project directory"} {
		t.Run(placement, func(t *testing.T) {
			f := newResourceFixture(t)
			base := filepath.Join(f.data, workspaceDirectory)
			path := base
			checkout := filepath.Join(filepath.Dir(f.data), "new source")
			resourceOK(t, os.Mkdir(checkout, 0700))
			common := filepath.Join(filepath.Dir(f.data), "separate git directory")
			fixtureGit(t, checkout, "init", "--initial-branch=fixture", "--separate-git-dir="+common)
			identity, err := project.Discover(t.Context(), checkout)
			resourceOK(t, err)
			if placement == "project directory" {
				resourceOK(t, os.Mkdir(base, 0700))
				path = filepath.Join(base, string(identity.ID))
			}
			resourceOK(t, os.Rename(checkout, path))
			f.repo, f.owner = path, identity.ID
			payload := filepath.Join(path, "payload")
			resourceOK(t, os.WriteFile(payload, []byte("fixture\n"), 0600))
			fixtureGit(t, path, "add", "payload")
			fixtureGit(t, path, "commit", "-m", "fixture")
			f.commit = fixtureGit(t, path, "rev-parse", "HEAD")
			resourceOK(t, os.WriteFile(payload, []byte("staged source edit\n"), 0600))
			fixtureGit(t, path, "add", "payload")
			beforeStatus := fixtureGit(t, path, "status", "--porcelain=v1")
			beforeRefs := fixtureGit(t, path, "show-ref")
			beforeIndex, err := os.ReadFile(filepath.Join(common, "index"))
			resourceOK(t, err)
			_, err = f.local.CreateProject(f.owner, tracking.ProjectDraft{Name: "source below data"})
			resourceOK(t, err)
			_, err = f.local.EnableProjectExecution(f.owner, 0, "operator")
			resourceOK(t, err)
			run := f.run(t, "reject source overlap")
			got, err := f.resources.Acquire(t.Context(), f.owner, run.ID, path, f.commit, []string{"db:overlap"})
			resourceError(t, err, ErrWorkspaceOwnership)
			if got.State != "" {
				t.Fatalf("unexpected resource state on rejected overlap: %+v", got)
			}
			_, err = f.resources.Get(f.owner, run.ID)
			resourceError(t, err, tracking.ErrNotFound)
			_, err = os.Lstat(filepath.Join(base, lockName))
			resourceError(t, err, os.ErrNotExist)
			afterIndex, err := os.ReadFile(filepath.Join(common, "index"))
			resourceOK(t, err)
			if beforeStatus != fixtureGit(t, path, "status", "--porcelain=v1") || beforeRefs != fixtureGit(t, path, "show-ref") ||
				!slices.Equal(beforeIndex, afterIndex) {
				t.Fatal("rejected overlap changed the original checkout, index, or refs")
			}
		})
	}
}

type resourceFixture struct {
	data, repo, commit string
	owner              project.ID
	settings           config.Config
	db                 *store.Store
	local              *tracking.Local
	resources          *Resources
}

func newResourceFixture(t *testing.T) *resourceFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	resourceOK(t, err)
	f := &resourceFixture{data: filepath.Join(root, "shipit data"), repo: filepath.Join(root, "test repo")}
	resourceOK(t, os.Mkdir(f.data, 0700))
	resourceOK(t, os.Mkdir(f.repo, 0700))
	fixtureGit(t, f.repo, "init", "--initial-branch=fixture")
	resourceOK(t, os.WriteFile(filepath.Join(f.repo, "payload"), []byte("committed payload\n"), 0600))
	fixtureGit(t, f.repo, "add", "payload")
	fixtureGit(t, f.repo, "commit", "-m", "fixture")
	f.commit = fixtureGit(t, f.repo, "rev-parse", "HEAD")
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	f.owner = identity.ID
	settingsPath := filepath.Join(root, "settings.json")
	resourceOK(t, os.WriteFile(settingsPath, []byte(`{"version":1,"backend":"todoist","global_concurrency":10}`), 0600))
	f.settings, err = config.Load(settingsPath)
	resourceOK(t, err)
	f.reopen(t)
	t.Cleanup(func() { resourceOK(t, f.db.Close()) })
	_, err = f.local.CreateProject(f.owner, tracking.ProjectDraft{Name: "synthetic resource project"})
	resourceOK(t, err)
	_, err = f.local.EnableProjectExecution(f.owner, 0, "operator")
	resourceOK(t, err)
	return f
}

func (f *resourceFixture) reopen(t *testing.T) {
	t.Helper()
	if f.db != nil {
		resourceOK(t, f.db.Close())
	}
	var err error
	f.db, err = store.Open(filepath.Join(f.data, "store.db"))
	resourceOK(t, err)
	f.local = tracking.NewLocal(f.db, func() time.Time { return time.Date(2026, 8, 4, 14, 0, 0, 0, time.UTC) })
	f.resources, err = NewResources(f.local, f.data)
	resourceOK(t, err)
}

func (f *resourceFixture) run(t *testing.T, title string) tracking.Run {
	t.Helper()
	task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: title, OriginalReport: "synthetic"})
	resourceOK(t, err)
	claim, err := f.local.Reservations(f.settings).Reserve(f.owner, task.ID, task.Revision)
	resourceOK(t, err)
	run, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	return run
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=Shipit fixture", "-c", "user.email=fixture@example.test"}, args...)...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func resourceOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func resourceError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestOwnedWorktreeInstallsProjectSkills(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "owned project skills")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	for _, root := range []string{".agents", ".claude"} {
		path := filepath.Join(root, "skills", "shipit-shape", "SKILL.md")
		_, err := os.ReadFile(filepath.Join(bundle.Worktree, path))
		resourceOK(t, err)
		if got := fixtureGit(t, bundle.Worktree, "check-ignore", path); got != path {
			t.Fatalf("not excluded: %q", got)
		}
	}
	edited := filepath.Join(bundle.Worktree, ".agents", "skills", "shipit-shape", "SKILL.md")
	data, err := os.ReadFile(edited)
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(edited, append([]byte("edited\n"), data...), 0600))
	_, err = f.resources.Release(t.Context(), f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	resourceOK(t, os.WriteFile(edited, data, 0600))
	_, err = f.resources.Release(t.Context(), f.owner, run.ID)
	resourceOK(t, err)
}
