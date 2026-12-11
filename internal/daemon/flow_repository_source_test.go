package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestCorrectionRepositoryAcceptanceRequiresMainWorktree(t *testing.T) {
	f := newResourceFixture(t)
	ctx := t.Context()
	root := t.TempDir()
	bare := filepath.Join(root, "bare.git")
	main := filepath.Join(root, "main")
	linked := filepath.Join(root, "secondary")
	fixtureGit(t, f.repo, "clone", "--bare", ".", bare)
	fixtureGit(t, bare, "worktree", "add", "--detach", main)
	fixtureGit(t, bare, "worktree", "add", "--detach", linked)
	identity, err := project.Discover(ctx, main)
	resourceOK(t, err)
	_, err = f.local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Repository source fixture"})
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	tree, err := project.MainWorktree(ctx, identity)
	resourceOK(t, err)
	if tree.Root != main {
		t.Fatalf("first registered worktree is %q, want %q", tree.Root, main)
	}

	resourceOK(t, os.WriteFile(filepath.Join(main, flow.RepositoryFile),
		[]byte(`{"phases":[{"name":"main"}],"done":"main"}`), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(linked, flow.RepositoryFile),
		[]byte(`{"phases":[{"name":"linked"}],"done":"linked"}`), 0600))
	view, err := resolveFlow(ctx, f.local, "", identity.ID, "")
	resourceOK(t, err)
	accepted, err := resolveFlow(ctx, f.local, "", identity.ID, view.Repository.Digest)
	resourceOK(t, err)
	other, err := flow.ReadRepository(linked)
	resourceOK(t, err)
	resourceOK(t, os.Rename(main, filepath.Join(root, "missing-main")))
	fallback, err := project.RegisteredWorktree(ctx, identity)
	resourceOK(t, err)
	if fallback.Root != linked {
		t.Fatalf("fallback fixture found %q, want %q", fallback.Root, linked)
	}

	_, err = resolveFlow(ctx, f.local, "", identity.ID, other.Digest)
	resourceError(t, err, tracking.ErrConflict)
	current, err := resolveFlow(ctx, f.local, "", identity.ID, "")
	resourceOK(t, err)
	if !current.ObservationUnavailable || current.Repository != nil || len(current.Paused) != 0 ||
		current.AcceptedDigest != accepted.AcceptedDigest || current.Definition.Done != "main" {
		t.Fatalf("missing main changed the reviewed flow: %+v", current)
	}
}
