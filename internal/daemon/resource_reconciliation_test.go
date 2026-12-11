package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestWorkspaceReconcilesInterruptedCreateAndRemoval(t *testing.T) {
	for _, boundary := range []string{"journal", "registered", "populated", "unlocked", "removed", "directory_removed"} {
		t.Run(boundary, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, boundary)
			w := f.journal(t, run)
			ctx := t.Context()
			if boundary != "journal" {
				resourceOK(t, w.checkRoot(true))
				resourceOK(t, w.git.add(ctx, w.owned.Worktree, f.commit, w.bundle.Token))
			}
			if boundary != "journal" && boundary != "registered" {
				proof, _, err := w.inspect(ctx)
				resourceOK(t, err)
				resourceOK(t, w.populate(ctx, proof))
			}
			f.reopen(t)
			ready, err := f.resources.Reconcile(ctx, f.owner, run.ID)
			resourceOK(t, err)
			if ready.State != tracking.ResourcesReady || ready.Worktree != w.owned.Worktree || fixtureGit(t, ready.Worktree, "rev-parse", "HEAD") != f.commit {
				t.Fatalf("interrupted acquisition did not resolve to the pinned worktree: %+v", ready)
			}
			repeated, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, []string{"db:shared"})
			resourceOK(t, err)
			if repeated.State != tracking.ResourcesReady || repeated.Worktree != ready.Worktree {
				t.Fatalf("matching replay changed workspace: %+v", repeated)
			}
			_, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
			resourceError(t, err, tracking.ErrConflict)

			switch boundary {
			case "unlocked", "removed", "directory_removed":
				record, err := f.local.GetRunResources(f.owner, run.ID)
				resourceOK(t, err)
				_, err = f.local.AdvanceRunResources(f.owner, run.ID, record.Revision, tracking.ResourcesRemoving, record.Worktree)
				resourceOK(t, err)
				fixtureGit(t, f.repo, "worktree", "unlock", "--", ready.Worktree)
				if boundary != "unlocked" {
					fixtureGit(t, f.repo, "worktree", "remove", "--", ready.Worktree)
				}
				if boundary == "directory_removed" {
					resourceOK(t, w.removeRoot())
				}
				f.reopen(t)
				var successor OwnedResources
				if boundary == "removed" {
					other := f.run(t, "different attempt before reconciliation")
					successor, err = f.resources.Acquire(ctx, f.owner, other.ID, f.repo, f.commit, []string{"db:successor"})
					resourceOK(t, err)
				}
				_, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, ready.Shared)
				resourceError(t, err, tracking.ErrConflict)
				released, err := f.resources.Reconcile(ctx, f.owner, run.ID)
				resourceOK(t, err)
				if released.State != tracking.ResourcesReleased {
					t.Fatalf("removal did not reconcile: %+v", released)
				}
				if boundary == "removed" && fixtureGit(t, successor.Worktree, "rev-parse", "HEAD") != f.commit {
					t.Fatal("prior removal affected the newly registered worktree")
				}
			default:
				_, err = f.resources.Release(ctx, f.owner, run.ID)
				resourceOK(t, err)
			}
			_, err = os.Lstat(ready.Directory)
			resourceError(t, err, os.ErrNotExist)
			if output := fixtureGit(t, f.repo, "worktree", "list", "--porcelain"); len(output) == 0 || strings.Contains(output, ready.Worktree) {
				t.Fatalf("removed run still registered: %s", output)
			}
			released, err := f.resources.Reconcile(ctx, f.owner, run.ID)
			resourceOK(t, err)
			if released.State != tracking.ResourcesReleased {
				t.Fatalf("released replay changed state: %+v", released)
			}
		})
	}
}

func TestWorkspaceRespectsExactRunAndRecovery(t *testing.T) {
	f := newResourceFixture(t)
	other := project.ID("0000000000000000000000000000000000000000000000000000000000000001")
	_, err := f.local.CreateProject(other, tracking.ProjectDraft{Name: "different project"})
	resourceOK(t, err)
	creating := f.run(t, "creating")
	pristine := f.run(t, "registered only")
	intended := f.run(t, "intended")
	ctx := t.Context()
	_, err = f.resources.Acquire(ctx, other, intended.ID, f.repo, f.commit, nil)
	resourceError(t, err, tracking.ErrConflict)
	_, err = f.resources.Acquire(ctx, f.owner, intended.ID, f.repo, "HEAD", nil)
	resourceError(t, err, tracking.ErrInvalid)
	f.journal(t, creating)
	w := f.journalWithName(t, pristine, "db:pristine")
	resourceOK(t, w.checkRoot(true))
	resourceOK(t, w.git.add(ctx, w.owned.Worktree, f.commit, w.bundle.Token))
	ready, err := f.resources.Acquire(ctx, f.owner, intended.ID, f.repo, f.commit, []string{"db:retained"})
	resourceOK(t, err)
	_, err = f.resources.Get(other, intended.ID)
	resourceError(t, err, tracking.ErrNotFound)
	_, grant, err := f.local.RecordLaunchIntent(f.owner, intended.ID, intended.Revision, nil)
	resourceOK(t, err)
	if !grant {
		t.Fatal("ready workspace did not pass launch barrier")
	}
	resourceOK(t, f.local.RecoverInterruptedExecutions(ctx))
	entries, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	if len(entries.Items) != 1 {
		t.Fatalf("expected the uncertain run inbox entry, got %+v", entries)
	}
	entry := entries.Items[0]
	_, err = f.local.ResolveInboxEntry(f.owner, entry.ID, entry.Revision,
		tracking.InboxResolutionInput{Actor: "operator", Disposition: tracking.InboxAcknowledged})
	resourceOK(t, err)
	_, err = f.resources.Release(ctx, f.owner, intended.ID)
	resourceError(t, err, tracking.ErrConflict)
	if observed, err := f.resources.Reconcile(ctx, f.owner, intended.ID); err != nil || observed.State != ready.State {
		t.Fatalf("uncertain run lost its workspace: %+v, %v", observed, err)
	}
	for _, run := range []tracking.Run{creating, pristine} {
		observed, err := f.resources.Reconcile(ctx, f.owner, run.ID)
		resourceError(t, err, tracking.ErrConflict)
		if observed.State != tracking.ResourcesCreating {
			t.Fatalf("reconciliation of inactive claim changed journal: %+v", observed)
		}
		observed, err = f.resources.Release(ctx, f.owner, run.ID)
		resourceOK(t, err)
		if observed.State != tracking.ResourcesReleased {
			t.Fatalf("explicit cleanup of proven no-intent run failed: %+v", observed)
		}
	}
	newRun := f.run(t, "competing with uncertain process")
	_, err = f.resources.Acquire(ctx, f.owner, newRun.ID, f.repo, f.commit, []string{"db:retained"})
	resourceError(t, err, tracking.ErrConflict)
}

func TestWorkspacePreservesDirtyAndAmbiguousPaths(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "preservation")
	owned, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:exclusive"})
	resourceOK(t, err)
	ctx := t.Context()
	payload := filepath.Join(owned.Worktree, "payload")
	dirty := []byte("work that must survive\n")
	for _, mode := range []string{"-", "--assume-unchanged", "--skip-worktree"} {
		if mode != "-" {
			fixtureGit(t, owned.Worktree, "update-index", mode, "payload")
		}
		resourceOK(t, os.WriteFile(payload, dirty, 0600))
		_, err := f.resources.Release(ctx, f.owner, run.ID)
		resourceError(t, err, ErrWorkspaceDirty)
		content, err := os.ReadFile(payload)
		resourceOK(t, err)
		if string(content) != string(dirty) {
			t.Fatal("dirty worktree content was lost")
		}
		if mode != "-" {
			fixtureGit(t, owned.Worktree, "update-index", "--no-"+mode[2:], "payload")
		}
		resourceOK(t, os.WriteFile(payload, []byte("committed payload\n"), 0600))
	}

	// A staged edit and the private checkout metadata survive cleanup.
	resourceOK(t, os.WriteFile(payload, dirty, 0600))
	fixtureGit(t, owned.Worktree, "add", "payload")
	staged := fixtureGit(t, owned.Worktree, "diff", "--cached", "--", "payload")
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	if got := fixtureGit(t, owned.Worktree, "diff", "--cached", "--", "payload"); got != staged || got == "" {
		t.Fatalf("workspace cleanup changed staged data: %q", got)
	}
	if got := fixtureGit(t, owned.Worktree, "rev-parse", "HEAD"); got != f.commit {
		t.Fatalf("workspace cleanup rewrote private HEAD: %s", got)
	}
	fixtureGit(t, owned.Worktree, "restore", "--staged", "--worktree", "--", "payload")

	exclude := filepath.Join(f.repo, ".git", "info", "exclude")
	previous, err := os.ReadFile(exclude)
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(exclude, append(previous, []byte("ignored.txt\n")...), 0600))
	ignored := filepath.Join(owned.Worktree, "ignored.txt")
	resourceOK(t, os.WriteFile(ignored, dirty, 0600))
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	resourceOK(t, os.Remove(ignored))
	fixtureGit(t, owned.Worktree, "switch", "-c", "preserve-branch")
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceDirty)
	fixtureGit(t, owned.Worktree, "switch", "--detach", f.commit)
	log := filepath.Join(owned.Directory, "notes")
	resourceOK(t, os.WriteFile(log, dirty, 0600))
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceFiles)
	resourceOK(t, os.Remove(log))
	fixtureGit(t, f.repo, "worktree", "unlock", "--", owned.Worktree)
	_, err = f.resources.Reconcile(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, ErrWorkspaceOwnership)
	record, err := f.local.GetRunResources(f.owner, run.ID)
	resourceOK(t, err)
	fixtureGit(t, f.repo, "worktree", "lock", "--reason", record.Token, "--", owned.Worktree)
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceOK(t, err)
}

func TestWorkspaceNeverAdoptsForeignPaths(t *testing.T) {
	for _, kind := range []string{"directory", "symlink", "unrelated symlink", "foreign registration", "different lock", "replaced worktree", "missing worktree", "missing marker"} {
		t.Run(kind, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, kind)
			w := f.journal(t, run)
			target := w.owned.Directory
			switch kind {
			case "directory":
				resourceOK(t, os.MkdirAll(target, 0700))
			case "symlink", "unrelated symlink":
				linkTarget := f.repo
				if kind == "unrelated symlink" {
					linkTarget = t.TempDir()
				}
				resourceOK(t, os.MkdirAll(filepath.Dir(target), 0700))
				resourceOK(t, os.Symlink(linkTarget, target))
			case "foreign registration", "different lock":
				resourceOK(t, w.checkRoot(true))
				args := []string{"worktree", "add", "--detach"}
				if kind == "different lock" {
					args = append(args, "--lock", "--reason", "outside Shipit")
				}
				fixtureGit(t, f.repo, append(args, "--", w.owned.Worktree, f.commit)...)
			case "replaced worktree", "missing worktree", "missing marker":
				_, err := f.resources.Reconcile(t.Context(), f.owner, run.ID)
				resourceOK(t, err)
				switch kind {
				case "missing marker":
					resourceOK(t, os.Remove(filepath.Join(target, workspaceMarker)))
				case "replaced worktree":
					backup := filepath.Join(t.TempDir(), "original")
					resourceOK(t, os.Rename(w.owned.Worktree, backup))
					resourceOK(t, os.Mkdir(w.owned.Worktree, 0700))
					pointer, err := os.ReadFile(filepath.Join(backup, ".git"))
					resourceOK(t, err)
					resourceOK(t, os.WriteFile(filepath.Join(w.owned.Worktree, ".git"), pointer, 0600))
				case "missing worktree":
					fixtureGit(t, f.repo, "worktree", "unlock", "--", w.owned.Worktree)
					fixtureGit(t, f.repo, "worktree", "remove", "--", w.owned.Worktree)
				}
			}
			_, err := f.resources.Reconcile(t.Context(), f.owner, run.ID)
			resourceError(t, err, ErrWorkspaceOwnership)
			_, err = f.resources.Release(t.Context(), f.owner, run.ID)
			resourceError(t, err, ErrWorkspaceOwnership)
			if _, err := os.Lstat(target); err != nil {
				t.Fatalf("ambiguous root was removed: %v", err)
			}
			other := f.run(t, "conflicting held lease")
			_, err = f.resources.Acquire(t.Context(), f.owner, other.ID, f.repo, f.commit, []string{"db:shared"})
			resourceError(t, err, tracking.ErrConflict)
		})
	}
}

func TestWorkspaceCancellationAndConcurrentAcquisition(t *testing.T) {
	f := newResourceFixture(t)
	first, second := f.run(t, "left"), f.run(t, "right")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.resources.Acquire(ctx, f.owner, first.ID, f.repo, f.commit, nil)
	resourceError(t, err, context.Canceled)
	_, err = f.resources.Release(ctx, f.owner, first.ID)
	resourceError(t, err, context.Canceled)
	_, err = f.resources.Get(f.owner, first.ID)
	resourceError(t, err, tracking.ErrNotFound)
	var group sync.WaitGroup
	type outcome struct {
		bundle OwnedResources
		err    error
	}
	results := make(chan outcome, 2)
	for _, run := range []tracking.Run{first, second} {
		group.Go(func() {
			bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"tcp:synthetic"})
			results <- outcome{bundle, err}
		})
	}
	group.Wait()
	close(results)
	var winner tracking.RunID
	var conflicts int
	for result := range results {
		switch {
		case errors.Is(result.err, tracking.ErrConflict):
			conflicts++
		case result.err == nil && result.bundle.State == tracking.ResourcesReady && winner == "":
			winner = result.bundle.RunID
		default:
			t.Fatalf("unexpected acquisition result: %+v", result)
		}
	}
	if conflicts != 1 || winner == "" {
		t.Fatalf("exclusive lease winner %s, conflicts %d", winner, conflicts)
	}
	_, err = f.resources.Release(t.Context(), f.owner, winner)
	resourceOK(t, err)
}

func (f *resourceFixture) journal(t *testing.T, run tracking.Run) workspace {
	t.Helper()
	return f.journalWithName(t, run, "db:shared")
}

func (f *resourceFixture) journalWithName(t *testing.T, run tracking.Run, name string) workspace {
	t.Helper()
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	bundle, err := f.local.BeginRunResources(f.owner, run.ID, tracking.ResourceSpec{
		DataDir: f.data, CommonDir: identity.CommonDir, Commit: f.commit, Shared: []string{name},
	})
	resourceOK(t, err)
	return workspace{bundle: bundle, owned: describeResources(bundle), git: resourceGit{commonDir: bundle.CommonDir}}
}
