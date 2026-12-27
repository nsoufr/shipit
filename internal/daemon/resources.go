package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

var (
	ErrWorkspaceOwnership = errors.New("workspace ownership is ambiguous; inspect the run directory and Git worktree registration before retrying")
	ErrWorkspaceDirty     = errors.New("workspace contains changes, ignored files, or a different HEAD; preserve and inspect it before retrying")
	ErrWorkspaceFiles     = errors.New("run directory contains additional files; preserve and inspect them before retrying")
	ErrWorkspaceGit       = errors.New("Git workspace operation failed; inspect the journal and reconcile before retrying")
	ErrWorkspaceFilters   = errors.New("repository configures Git filters that require separate workspace preparation")
)

const workspaceDirectory = "workspaces"

// OwnedResources describes one run's paths and exact host-wide logical leases.
// Directory is private run storage and contains Worktree and an owner marker.
// Shared names reserve no real ports and provision no external services.
type OwnedResources struct {
	ProjectID project.ID
	RunID     tracking.RunID
	State     tracking.ResourceState
	Commit    string
	Directory string
	Worktree  string
	Namespace string
	Shared    []string
}

// Resources is the daemon-owned workspace manager. The sole store-owning
// daemon uses one instance. Calls are serialized across the Git operations and
// durable journal transitions. No call grants permission to launch a run.
type Resources struct {
	local           *tracking.Local
	todoist         *todoist.Backend
	todoistAuth     *todoistAuth
	phaseRuns       *phaseRuns
	flowCredentials flowCredentials
	changes         *changeWaits
	control         *shutdownControl
	dispatch        *dispatchSessions
	active          activeRuns
	started         time.Time
	dataDir         string
	configFile      string
	mu              sync.Mutex
}

func NewResources(local *tracking.Local, dataDir string) (*Resources, error) {
	if local == nil || !validPath(dataDir) {
		return nil, tracking.ErrInvalid
	}
	return &Resources{local: local, dataDir: dataDir}, nil
}

// Get reads the exact run's durable journal, independently of tracking vendor.
// It does not check the filesystem or determine whether any process is alive.
func (m *Resources) Get(owner project.ID, id tracking.RunID) (OwnedResources, error) {
	bundle, err := m.local.GetRunResources(owner, id)
	if err != nil {
		return OwnedResources{}, err
	}
	return describeResources(bundle), nil
}

// Acquire prepares an exact run with a detached checkout of a full commit ID.
// A failed/uncertain operation may leave a creating journal and held leases.
func (m *Resources) Acquire(ctx context.Context, owner project.ID, id tracking.RunID, repository, commit string, shared []string) (OwnedResources, error) {
	if !owner.Valid() || !id.Valid() || repository == "" || !tracking.ValidResourceCommit(commit) {
		return OwnedResources{}, tracking.ErrInvalid
	}
	identity, err := project.Discover(ctx, repository)
	if err != nil {
		return OwnedResources{}, err
	}
	if identity.ID != owner {
		return OwnedResources{}, tracking.ErrConflict
	}
	return m.acquireSource(ctx, identity, id, commit, shared)
}

func (m *Resources) acquireSource(ctx context.Context, identity project.Identity, id tracking.RunID, commit string, shared []string) (OwnedResources, error) {
	owner := identity.ID
	return m.operate(ctx, func() (OwnedResources, error) {
		git := resourceGit{commonDir: identity.CommonDir}
		if err := git.verifySource(ctx, owner, id, m.dataDir, commit); err != nil {
			return OwnedResources{}, err
		}
		bundle, err := m.local.BeginRunResources(owner, id, tracking.ResourceSpec{
			CommonDir: identity.CommonDir, DataDir: m.dataDir, Commit: commit, Shared: shared,
		})
		if err != nil {
			return OwnedResources{}, err
		}
		if bundle.State != tracking.ResourcesCreating && bundle.State != tracking.ResourcesReady {
			return OwnedResources{}, tracking.ErrConflict
		}
		return m.reconcile(ctx, bundle)
	})
}

// Reconcile checks a creating/ready workspace or resumes an already
// journaled removal. A prepared claim released during startup requires
// explicit Release, which can remove its resources without reactivating it.
func (m *Resources) Reconcile(ctx context.Context, owner project.ID, id tracking.RunID) (OwnedResources, error) {
	return m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.GetRunResources(owner, id)
		if err != nil {
			return OwnedResources{}, err
		}
		if bundle.State == tracking.ResourcesCreating {
			if _, err := m.local.BeginRunResources(owner, id, bundle.ResourceSpec); err != nil {
				return describeResources(bundle), err
			}
		}
		return m.reconcile(ctx, bundle)
	})
}

// Release cleans resources for a never-launched run or one whose managed
// harness attempt has published positive process-stop evidence. A workspace
// where a person could have reopened the run's conversation is also kept
// while a process runs in it, or when that cannot be checked: nothing
// records the end of a session the daemon did not observe.
func (m *Resources) Release(ctx context.Context, owner project.ID, id tracking.RunID) (OwnedResources, error) {
	return m.operate(ctx, func() (OwnedResources, error) {
		bundle, err := m.local.GetRunResources(owner, id)
		if err != nil || bundle.State == tracking.ResourcesReleased {
			return describeResources(bundle), err
		}
		reopened, err := m.local.CheckRunResourceRemoval(owner, id)
		if err != nil {
			return describeResources(bundle), err
		}
		if reopened {
			switch _, processes, err := listWorkspaceProcesses(bundle); {
			case err != nil:
				return describeResources(bundle), fmt.Errorf("%w: the check for processes failed", ErrWorkspaceLive)
			case len(processes) != 0:
				return describeResources(bundle), fmt.Errorf("%w: process %d works in it", ErrWorkspaceLive, processes[0].PID)
			}
		}
		if bundle.Main != "" {
			return m.releaseMain(ctx, bundle)
		}
		return m.withWorkspace(ctx, bundle, m.removeWorkspace)
	})
}

func (m *Resources) operate(ctx context.Context, work func() (OwnedResources, error)) (OwnedResources, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return OwnedResources{}, err
	}
	return work()
}

func (m *Resources) reconcile(ctx context.Context, bundle tracking.RunResources) (OwnedResources, error) {
	if bundle.State == tracking.ResourcesReleased {
		return describeResources(bundle), nil
	}
	if bundle.State == tracking.ResourcesRemoving {
		return m.withWorkspace(ctx, bundle, m.removeWorkspace)
	}
	return m.withWorkspace(ctx, bundle, m.prepareWorkspace)
}

func (m *Resources) withWorkspace(ctx context.Context, bundle tracking.RunResources,
	work func(context.Context, workspace) (OwnedResources, error)) (OwnedResources, error) {
	result := describeResources(bundle)
	if bundle.DataDir != m.dataDir {
		return result, ErrWorkspaceOwnership
	}
	git := resourceGit{commonDir: bundle.CommonDir}
	if err := git.verifySource(ctx, bundle.ProjectID, bundle.RunID, bundle.DataDir, bundle.Commit); err != nil {
		return result, err
	}
	if err := ownedDirectory(m.dataDir, false, false); err != nil {
		return result, errors.Join(ErrWorkspaceOwnership, err)
	}
	base := filepath.Join(m.dataDir, workspaceDirectory)
	if err := ownedDirectory(base, true, true); err != nil {
		return result, errors.Join(ErrWorkspaceOwnership, err)
	}
	// Supply a duplicate to Git so an operation outliving the daemon still
	// fences the next manager until the inherited descriptor is closed.
	lock, err := lockRuntime(base)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	git.lock = lock
	return work(ctx, workspace{bundle: bundle, owned: result, git: git})
}

func (m *Resources) prepareWorkspace(ctx context.Context, w workspace) (OwnedResources, error) {
	creating := w.bundle.State == tracking.ResourcesCreating
	if err := w.checkRoot(creating); err != nil {
		return w.owned, err
	}
	proof, locked, err := w.inspect(ctx)
	if err != nil {
		return w.owned, err
	}
	if !creating {
		if !locked || !matchesWorktree(w.bundle.Worktree, proof) {
			return w.owned, ErrWorkspaceOwnership
		}
		return w.owned, nil
	}
	if proof == nil {
		if err := w.git.add(ctx, w.owned.Worktree, w.bundle.Commit, w.bundle.Token); err != nil {
			return w.owned, err
		}
		proof, locked, err = w.inspect(ctx)
		if err != nil {
			return w.owned, err
		}
	}
	if proof == nil || !locked {
		return w.owned, ErrWorkspaceOwnership
	}
	if err := w.populate(ctx, proof); err != nil {
		return w.owned, err
	}
	m.installWorkspaceSkills(ctx, w)
	updated, err := m.advanceResources(ctx, w.bundle, tracking.ResourcesReady, proof)
	if err != nil {
		return w.owned, err
	}
	return describeResources(updated), nil
}

func (m *Resources) removeWorkspace(ctx context.Context, w workspace) (OwnedResources, error) {
	rootErr := w.checkRoot(false)
	if rootErr != nil && !errors.Is(rootErr, os.ErrNotExist) {
		return w.owned, rootErr
	}
	proof, locked, err := w.inspect(ctx)
	if err != nil {
		return w.owned, err
	}
	if proof != nil && (rootErr != nil || w.bundle.State != tracking.ResourcesRemoving && !locked ||
		w.bundle.State == tracking.ResourcesRemoving && w.bundle.Worktree == nil ||
		w.bundle.Worktree != nil && !matchesWorktree(w.bundle.Worktree, proof)) {
		return w.owned, ErrWorkspaceOwnership
	}
	if proof == nil && w.bundle.State == tracking.ResourcesReady {
		return w.owned, ErrWorkspaceOwnership
	}
	if rootErr == nil {
		if err := w.checkRootFiles(); err != nil {
			return w.owned, err
		}
	}
	var needsCheckout bool
	if proof != nil {
		fromCreating := w.bundle.State == tracking.ResourcesCreating || w.bundle.State == tracking.ResourcesRemoving && w.bundle.Revision == 2
		needsCheckout, err = w.inspectRemoval(ctx, proof, fromCreating)
		if err != nil {
			return w.owned, err
		}
	}
	if w.bundle.State != tracking.ResourcesRemoving {
		updated, err := m.advanceResources(ctx, w.bundle, tracking.ResourcesRemoving, proof)
		if err != nil {
			return w.owned, err
		}
		w.bundle, w.owned = updated, describeResources(updated)
	}
	if proof != nil {
		// Git treats a fresh --no-checkout worktree as dirty until its index
		// and files are materialized. Populate only a proven pristine one.
		if needsCheckout {
			if err := w.populate(ctx, proof); err != nil {
				return w.owned, err
			}
		}
		if err := w.git.remove(ctx, w.owned.Worktree, locked); err != nil {
			return w.owned, err
		}
		remaining, _, err := w.inspect(ctx)
		if err != nil {
			return w.owned, err
		}
		if remaining != nil {
			return w.owned, ErrWorkspaceOwnership
		}
	}
	if rootErr == nil {
		if err := w.removeRoot(); err != nil {
			return w.owned, err
		}
	}
	updated, err := m.advanceResources(ctx, w.bundle, tracking.ResourcesReleased, w.bundle.Worktree)
	if err != nil {
		return w.owned, err
	}
	return describeResources(updated), nil
}

func (m *Resources) advanceResources(ctx context.Context, bundle tracking.RunResources, state tracking.ResourceState, proof *tracking.WorktreeIdentity) (tracking.RunResources, error) {
	if err := ctx.Err(); err != nil {
		return tracking.RunResources{}, err
	}
	return m.local.AdvanceRunResources(bundle.ProjectID, bundle.RunID, bundle.Revision, state, proof)
}

// RunCheckoutRoot is the directory that holds a project's run
// directories. A run's checkout is <root>/<run>/checkout-<run>.
func RunCheckoutRoot(dataDir string, owner project.ID) string {
	return filepath.Join(dataDir, workspaceDirectory, string(owner))
}

func resourceRunDirectory(dataDir string, owner project.ID, run tracking.RunID) string {
	return filepath.Join(RunCheckoutRoot(dataDir, owner), string(run))
}

// IsRunCheckout recognizes the reserved directory of a detached run checkout.
func IsRunCheckout(dataDir string, owner project.ID, checkout string) bool {
	run := tracking.RunID(filepath.Base(filepath.Dir(checkout)))
	return run.Valid() && checkout == filepath.Join(resourceRunDirectory(dataDir, owner, run), "checkout-"+string(run))
}

func describeResources(bundle tracking.RunResources) OwnedResources {
	if bundle.RunID == "" {
		return OwnedResources{}
	}
	dir := resourceRunDirectory(bundle.DataDir, bundle.ProjectID, bundle.RunID)
	checkout := filepath.Join(dir, "checkout-"+string(bundle.RunID))
	if bundle.Main != "" {
		checkout = bundle.Main
	}
	return OwnedResources{
		ProjectID: bundle.ProjectID, RunID: bundle.RunID, State: bundle.State, Commit: bundle.Commit,
		Directory: dir, Worktree: checkout, Namespace: string(bundle.ProjectID) + "." + string(bundle.RunID),
		Shared: bundle.Shared,
	}
}
