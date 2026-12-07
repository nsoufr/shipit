package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestWorkspaceGitIsolationAndCommandFailures(t *testing.T) {
	f := newResourceFixture(t)
	git := resourceGit{commonDir: filepath.Join(f.repo, ".git")}
	run := f.run(t, "git fault boundaries")
	lease := []string{"db:lease"}
	ctx := t.Context()
	_, err := NewResources(nil, f.data)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, tracking.ErrNotFound)
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, tracking.ErrNotFound)
	foreign := project.ID(strings.Repeat("1", 64))
	resourceError(t, git.verifySource(ctx, foreign, run.ID, f.data, f.commit), ErrWorkspaceOwnership)
	resourceError(t, git.verifySource(ctx, f.owner, run.ID, git.commonDir, f.commit), ErrWorkspaceOwnership)
	resourceError(t, git.verifySource(ctx, f.owner, run.ID, f.repo, f.commit), ErrWorkspaceOwnership)
	resourceOK(t, os.Chmod(git.commonDir, 0777))
	resourceError(t, git.verifySource(ctx, f.owner, run.ID, f.data, f.commit), ErrWorkspaceOwnership)
	resourceOK(t, os.Chmod(git.commonDir, 0700))
	adminRoot := filepath.Join(git.commonDir, "worktrees")
	resourceOK(t, os.Symlink(f.data, adminRoot))
	resourceError(t, git.verifySource(ctx, f.owner, run.ID, f.data, f.commit), ErrWorkspaceOwnership)
	resourceOK(t, os.Remove(adminRoot))
	fixtureGit(t, f.repo, "tag", "-a", "annotated", "-m", "synthetic")
	tag := fixtureGit(t, f.repo, "rev-parse", "annotated")
	_, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, tag, lease)
	resourceError(t, err, tracking.ErrInvalid)
	_, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, strings.Repeat("c", 40), lease)
	resourceError(t, err, ErrWorkspaceGit)
	_, err = f.resources.Get(f.owner, run.ID)
	resourceError(t, err, tracking.ErrNotFound)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = git.run(canceled, "", "rev-parse", "HEAD")
	resourceError(t, err, context.Canceled)

	hookDir := t.TempDir()
	hookOutput := filepath.Join(hookDir, "ran")
	resourceOK(t, os.WriteFile(filepath.Join(hookDir, "post-checkout"), []byte("#!/bin/sh\nprintf x > \"$SHIPIT_TEST_HOOK_OUTPUT\"\n"), 0700))
	fixtureGit(t, f.repo, "config", "core.hooksPath", hookDir)
	t.Setenv("SHIPIT_TEST_HOOK_OUTPUT", hookOutput)
	ambiguous := filepath.Join(t.TempDir(), "ambient-index")
	t.Setenv("GIT_INDEX_FILE", ambiguous)
	t.Setenv("GIT_WORK_TREE", f.data)
	t.Setenv("GIT_DIR", f.data)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "filter.malicious.process")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	fixtureGit(t, f.repo, "config", "core.fsmonitor", filepath.Join(hookDir, "post-checkout"))

	installResourceGitFault(t)
	for _, mode := range []string{"common exit", "bad common", "list exit", "list malformed", "add exit", "post-add list exit", "config exit", "read-tree exit", "ls-files exit", "status exit"} {
		t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", mode)
		_, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, lease)
		if mode == "bad common" || mode == "list malformed" {
			resourceError(t, err, ErrWorkspaceOwnership)
		} else {
			resourceError(t, err, ErrWorkspaceGit)
		}
	}
	t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", "")
	fixtureGit(t, f.repo, "config", "filter.fixture.smudge", filepath.Join(hookDir, "post-checkout"))
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceFilters)
	fixtureGit(t, f.repo, "config", "--remove-section", "filter.fixture")
	ready, err := f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceOK(t, err)
	if ready.State != tracking.ResourcesReady {
		t.Fatalf("Git failures left no reconcilable workspace: %+v", ready)
	}
	for _, path := range []string{hookOutput, ambiguous} {
		_, err := os.Lstat(path)
		resourceError(t, err, os.ErrNotExist)
	}
	for _, mode := range []string{"unlock exit", "remove exit", "remove pretends", "post-remove list exit"} {
		t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", mode)
		observed, err := f.resources.Release(ctx, f.owner, run.ID)
		if mode == "remove pretends" {
			resourceError(t, err, ErrWorkspaceOwnership)
		} else {
			resourceError(t, err, ErrWorkspaceGit)
		}
		if observed.State != tracking.ResourcesRemoving {
			t.Fatalf("uncertain removal %s returned %+v", mode, observed)
		}
	}
	t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", "")
	result, err := f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceOK(t, err)
	if result.State != tracking.ResourcesReleased {
		t.Fatalf("removal remained journaled after recovery: %+v", result)
	}
	_, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, lease)
	resourceError(t, err, tracking.ErrConflict)
}

func TestWorkspaceConservativeFilesystemFailures(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "filesystem faults")
	w := f.journal(t, run)
	ctx := t.Context()
	resourceOK(t, os.Chmod(f.data, 0777))
	_, err := f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
	resourceOK(t, os.Chmod(f.data, 0700))
	base := filepath.Join(f.data, workspaceDirectory)
	resourceOK(t, os.WriteFile(base, nil, 0600))
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
	resourceOK(t, os.Remove(base))
	resourceOK(t, os.Mkdir(base, 0700))
	lock, err := lockRuntime(base)
	resourceOK(t, err)
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrSocketInUse)
	resourceOK(t, lock.Close())
	moved, err := NewResources(f.local, t.TempDir())
	resourceOK(t, err)
	_, err = moved.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
	resourceOK(t, os.Rename(w.git.commonDir, filepath.Join(t.TempDir(), "moved")))
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
}

func TestWorkspacePrivateMetadataFailures(t *testing.T) {
	for _, scenario := range []string{"marker exists", "oversized marker", "marker is a directory", "directory too long", "parent not owned", "root cannot empty", "directory disappeared"} {
		t.Run(scenario, func(t *testing.T) {
			f := newResourceFixture(t)
			w := f.journal(t, f.run(t, scenario))
			marker := filepath.Join(w.owned.Directory, workspaceMarker)
			switch scenario {
			case "marker exists":
				resourceOK(t, w.checkRoot(true))
				resourceError(t, w.writeMarker(), ErrWorkspaceOwnership)
			case "oversized marker", "marker is a directory":
				resourceOK(t, w.checkRoot(true))
				if scenario == "marker is a directory" {
					resourceOK(t, os.Remove(marker))
					resourceOK(t, os.Mkdir(marker, 0700))
				} else {
					resourceOK(t, os.WriteFile(marker, make([]byte, 8193), 0600))
				}
				resourceError(t, w.checkRoot(false), ErrWorkspaceOwnership)
			case "directory too long":
				w.owned.Directory = filepath.Join(filepath.Dir(w.owned.Directory), strings.Repeat("x", 256))
				resourceError(t, w.checkRoot(true), ErrWorkspaceOwnership)
			case "parent not owned":
				resourceOK(t, os.MkdirAll(filepath.Dir(w.owned.Directory), 0700))
				resourceOK(t, os.Chmod(filepath.Dir(w.owned.Directory), 0777))
				resourceError(t, w.checkRoot(false), ErrWorkspaceOwnership)
			case "root cannot empty":
				resourceOK(t, w.checkRoot(true))
				resourceOK(t, os.WriteFile(w.owned.Worktree, []byte("preserved object"), 0600))
				if err := w.removeRoot(); err == nil {
					t.Fatal("nonempty run directory disappeared")
				}
				resourceError(t, w.removeRoot(), ErrWorkspaceOwnership)
			case "directory disappeared":
				resourceError(t, w.checkRoot(false), os.ErrNotExist)
				resourceError(t, w.checkRootFiles(), os.ErrNotExist)
			}
		})
	}
}

func TestWorkspaceStrictLinkedMetadata(t *testing.T) {
	for _, fault := range []string{"missing checkout", "invalid .git", "admin mode", "admin parent mode", "back pointer", "common pointer", "missing head", "index symlink", "unsearchable index", "registration alias", "absent target but admin exists", "prepared cutoff"} {
		t.Run(fault, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, fault)
			w := f.journal(t, run)
			resourceOK(t, w.checkRoot(true))
			resourceOK(t, w.git.add(t.Context(), w.owned.Worktree, f.commit, w.bundle.Token))
			proof, _, err := w.inspect(t.Context())
			resourceOK(t, err)
			admin := w.adminDir(proof)
			switch fault {
			case "missing checkout":
				resourceOK(t, os.Rename(w.owned.Worktree, filepath.Join(t.TempDir(), "moved")))
			case "invalid .git":
				resourceOK(t, os.WriteFile(filepath.Join(w.owned.Worktree, ".git"), []byte("gitdir: /some/other/repo\n"), 0600))
			case "admin mode":
				resourceOK(t, os.Chmod(admin, 0775))
			case "admin parent mode":
				resourceOK(t, os.Chmod(filepath.Dir(admin), 0775))
			case "back pointer", "common pointer":
				name := "gitdir"
				if fault == "common pointer" {
					name = "commondir"
				}
				// Some Git versions omit a broken registration. Calling inspect
				// with a faithful list replay still exercises the reciprocal check.
				output := fixtureGit(t, f.repo, "worktree", "list", "--porcelain", "-z")
				list := filepath.Join(t.TempDir(), "list")
				resourceOK(t, os.WriteFile(list, []byte(output), 0600))
				installResourceGitFault(t)
				t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", "list replay")
				t.Setenv("SHIPIT_TEST_RESOURCE_GIT_LIST", list)
				resourceOK(t, os.WriteFile(filepath.Join(admin, name), []byte("/foreign\n"), 0600))
			case "missing head":
				resourceOK(t, os.Remove(filepath.Join(admin, "HEAD")))
				resourceError(t, w.pinned(proof), ErrWorkspaceOwnership)
				resourceError(t, w.populate(t.Context(), proof), ErrWorkspaceOwnership)
				return
			case "index symlink":
				resourceOK(t, os.Symlink(filepath.Join(f.repo, ".git", "index"), filepath.Join(admin, "index")))
				resourceError(t, w.populate(t.Context(), proof), ErrWorkspaceOwnership)
				return
			case "unsearchable index":
				resourceOK(t, os.Chmod(admin, 0200))
				defer func() { resourceOK(t, os.Chmod(admin, 0700)) }()
				_, err := w.pristine(proof)
				resourceError(t, err, os.ErrPermission)
				return
			case "registration alias":
				installResourceGitFault(t)
				t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", "bad alias")
				t.Setenv("SHIPIT_TEST_RESOURCE_GIT_LIST", strings.ToUpper(w.owned.Worktree))
			case "absent target but admin exists":
				w.bundle.Worktree = proof
				resourceOK(t, os.Rename(w.owned.Worktree, filepath.Join(t.TempDir(), "moved")))
				resourceOK(t, os.WriteFile(filepath.Join(admin, "gitdir"), []byte("/different/.git\n"), 0600))
			case "prepared cutoff":
				canceled, cancel := context.WithCancel(t.Context())
				cancel()
				_, err := f.resources.advanceResources(canceled, w.bundle, tracking.ResourcesReady, proof)
				resourceError(t, err, context.Canceled)
				return
			}
			_, _, err = w.inspect(t.Context())
			resourceError(t, err, ErrWorkspaceOwnership)
		})
	}
}

func TestWorkspaceReleaseFaultAfterJournaling(t *testing.T) {
	for _, mode := range []string{"read-tree exit", "remove leaves extra"} {
		t.Run(mode, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, mode)
			w := f.journal(t, run)
			resourceOK(t, w.checkRoot(true))
			resourceOK(t, w.git.add(t.Context(), w.owned.Worktree, f.commit, w.bundle.Token))
			installResourceGitFault(t)
			extra := filepath.Join(w.owned.Directory, "extra")
			t.Setenv("SHIPIT_TEST_RESOURCE_GIT_EXTRA", extra)
			t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", mode)
			result, err := f.resources.Release(t.Context(), f.owner, run.ID)
			if mode == "read-tree exit" {
				resourceError(t, err, ErrWorkspaceGit)
			} else {
				resourceError(t, err, ErrWorkspaceFiles)
				contents, err := os.ReadFile(extra)
				resourceOK(t, err)
				if string(contents) != "foreign\n" {
					t.Fatalf("unrelated file contents changed: %q", contents)
				}
				resourceOK(t, os.Remove(extra))
			}
			if result.State != tracking.ResourcesRemoving {
				t.Fatalf("expected journaled removal after uncertain cleanup: %+v", result)
			}
			t.Setenv("SHIPIT_TEST_RESOURCE_GIT_FAULT", "")
			result, err = f.resources.Reconcile(t.Context(), f.owner, run.ID)
			resourceOK(t, err)
			if result.State != tracking.ResourcesReleased {
				t.Fatalf("expected reconciled release: %+v", result)
			}
		})
	}
}

func TestWorkspaceRejectsDataInsideSeparateGitCheckout(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	resourceOK(t, err)
	checkout, common := filepath.Join(root, "source"), filepath.Join(root, "git files")
	resourceOK(t, os.Mkdir(checkout, 0700))
	fixtureGit(t, checkout, "init", "--separate-git-dir="+common)
	fixtureGit(t, checkout, "commit", "--allow-empty", "-m", "synthetic")
	commit := fixtureGit(t, checkout, "rev-parse", "HEAD")
	identity, err := project.Discover(t.Context(), checkout)
	resourceOK(t, err)
	data := filepath.Join(checkout, "data")
	resourceOK(t, os.Mkdir(data, 0700))
	git := resourceGit{commonDir: identity.CommonDir}
	const run tracking.RunID = "run_11111111111111111111111111111111"
	resourceError(t, git.verifySource(t.Context(), identity.ID, run, data, commit), ErrWorkspaceOwnership)
	siblingData := filepath.Join(root, "shipit data")
	resourceOK(t, os.Mkdir(siblingData, 0700))
	resourceOK(t, git.verifySource(t.Context(), identity.ID, run, siblingData, commit))
	linked := filepath.Join(root, "stale worktree")
	fixtureGit(t, checkout, "worktree", "add", "--detach", linked, commit)
	resourceOK(t, os.Remove(filepath.Join(linked, ".git")))
	linkedData := filepath.Join(linked, "data")
	resourceOK(t, os.Mkdir(linkedData, 0700))
	resourceError(t, git.verifySource(t.Context(), identity.ID, run, linkedData, commit), ErrWorkspaceOwnership)
}

func TestWorkspaceRetainsJournalAfterDatabaseFailure(t *testing.T) {
	for _, at := range []tracking.ResourceState{tracking.ResourcesReady, tracking.ResourcesRemoving, tracking.ResourcesReleased} {
		t.Run(string(at), func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, "store snapshot")
			w := f.journal(t, run)
			if at != tracking.ResourcesReady {
				_, err := f.resources.Reconcile(t.Context(), f.owner, run.ID)
				resourceOK(t, err)
			}
			var calls int
			f.local = tracking.NewLocal(f.db, func() time.Time {
				calls++
				if calls == 1 && at != tracking.ResourcesReleased || calls == 2 && at == tracking.ResourcesReleased {
					resourceOK(t, f.db.Close())
				}
				return time.Date(2026, 8, 4, 14, 0, 0, 0, time.UTC)
			})
			var err error
			f.resources, err = NewResources(f.local, f.data)
			resourceOK(t, err)
			if at == tracking.ResourcesReady {
				_, err = f.resources.Reconcile(t.Context(), f.owner, run.ID)
			} else {
				_, err = f.resources.Release(t.Context(), f.owner, run.ID)
			}
			resourceError(t, err, store.ErrClosed)
			f.reopen(t)
			stored, err := f.resources.Get(f.owner, run.ID)
			resourceOK(t, err)
			if at == tracking.ResourcesRemoving && stored.State != tracking.ResourcesReady || at == tracking.ResourcesReady && stored.State != tracking.ResourcesCreating ||
				at == tracking.ResourcesReleased && stored.State != tracking.ResourcesRemoving {
				t.Fatalf("failed %s transition did not retain predecessor: %+v", at, stored)
			}
			_, err = f.resources.Release(t.Context(), f.owner, run.ID)
			resourceOK(t, err)
			_, err = os.Lstat(w.owned.Directory)
			resourceError(t, err, os.ErrNotExist)
		})
	}
}

func installResourceGitFault(t *testing.T) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	resourceOK(t, err)
	dir := t.TempDir()
	marker := filepath.Join(dir, "command-finished")
	script := `#!/bin/sh
command_line=" $* "
case "$SHIPIT_TEST_RESOURCE_GIT_FAULT:$command_line" in
  'bad common:'*' rev-parse --path-format=absolute --git-common-dir '*) printf '/different/common\n'; exit 0 ;;
  'list malformed:'*' worktree list '*) printf 'worktree relative\000'; exit 0 ;;
  'list replay:'*' worktree list '*) exec cat "$SHIPIT_TEST_RESOURCE_GIT_LIST" ;;
  'bad alias:'*' worktree list '*) printf 'worktree %s\000' "$SHIPIT_TEST_RESOURCE_GIT_LIST"; exit 0 ;;
  'common exit:'*' rev-parse --path-format=absolute --git-common-dir '*) exit 4 ;;
  'list exit:'*' worktree list '*|'add exit:'*' worktree add '*|'config exit:'*' config --includes '*|\
  'read-tree exit:'*' read-tree '*|'ls-files exit:'*' ls-files '*|'status exit:'*' status '*|\
  'unlock exit:'*' worktree unlock '*|'remove exit:'*' worktree remove '*) exit 4 ;;
  'remove pretends:'*' worktree remove '*) exit 0 ;;
  'remove leaves extra:'*' worktree remove '*)
    "$SHIPIT_TEST_RESOURCE_REAL_GIT" "$@" || exit "$?"
    printf 'foreign\n' > "$SHIPIT_TEST_RESOURCE_GIT_EXTRA"
    exit 0 ;;
  'post-add list exit:'*' worktree add '*|'post-remove list exit:'*' worktree remove '*)
    "$SHIPIT_TEST_RESOURCE_REAL_GIT" "$@" || exit "$?"
    printf 'exit\n' > "$SHIPIT_TEST_RESOURCE_GIT_MARKER"
    exit 0 ;;
  'post-add list exit:'*' worktree list '*|'post-remove list exit:'*' worktree list '*)
    if test -f "$SHIPIT_TEST_RESOURCE_GIT_MARKER"; then rm "$SHIPIT_TEST_RESOURCE_GIT_MARKER"; exit 4; fi ;;
esac
exec "$SHIPIT_TEST_RESOURCE_REAL_GIT" "$@"
`
	resourceOK(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("SHIPIT_TEST_RESOURCE_REAL_GIT", realGit)
	t.Setenv("SHIPIT_TEST_RESOURCE_GIT_MARKER", marker)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
