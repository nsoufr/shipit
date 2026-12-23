package tracking

import (
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	resourceAuditNamespace = "execution.resources"
	resourceLeaseNamespace = "execution.resource_leases"
	maxSharedResources     = 32
)

// ResourceState is the durable boundary around Git and filesystem operations.
type ResourceState string

const (
	ResourcesCreating ResourceState = "creating"
	ResourcesReady    ResourceState = "ready"
	ResourcesRemoving ResourceState = "removing"
	ResourcesReleased ResourceState = "released"
)

// ResourceSpec is immutable after the run first acquires its logical leases.
// Shared names are exact host-wide keys, supplied consistently by callers.
type ResourceSpec struct {
	Main      string   `json:"main_worktree,omitempty"`
	DataDir   string   `json:"data_dir"`
	CommonDir string   `json:"common_dir"`
	Commit    string   `json:"commit"`
	Shared    []string `json:"shared"`
}

// FileIdentity records an inode observed by the daemon on its local host.
type FileIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// WorktreeIdentity records the exact pair of linked Git directories before
// the daemon can unlock the registration for non-forced removal.
type WorktreeIdentity struct {
	Checkout FileIdentity `json:"checkout"`
	Admin    FileIdentity `json:"admin"`
	Name     string       `json:"name"`
}

// RunResources is the daemon's private resource ledger record. The token
// proves a filesystem operation belongs to the run and is kept from harnesses.
type RunResources struct {
	ProjectID project.ID `json:"project_id"`
	RunID     RunID      `json:"run_id"`
	ResourceSpec
	Token     string            `json:"token"`
	State     ResourceState     `json:"state"`
	Revision  uint64            `json:"revision"`
	UpdatedAt time.Time         `json:"updated_at"`
	Worktree  *WorktreeIdentity `json:"worktree,omitempty"`
}

// BeginRunResources journals intent and acquires the complete set of named
// leases in one transaction. Replays with an identical spec are read-only.
// Only the daemon resource manager should call these ledger mutations.
func (l *Local) BeginRunResources(owner project.ID, id RunID, spec ResourceSpec) (RunResources, error) {
	if !owner.Valid() || !id.Valid() || len(spec.Shared) > maxSharedResources {
		return RunResources{}, ErrInvalid
	}
	spec.Shared = append([]string{}, spec.Shared...)
	slices.Sort(spec.Shared)
	if !validResourceSpec(spec) {
		return RunResources{}, ErrInvalid
	}

	var observed eligibilityRecords
	var run Run
	var bundle RunResources
	var changes []store.Change
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		current, binding, err := readRun(&observed, owner, id)
		run = current
		if err != nil {
			return err
		}
		bundle, err = readRunResources(&observed, owner, id)
		if err == nil && (!sameResourceSpec(bundle.ResourceSpec, spec) || bundle.State == ResourcesCreating && !canPrepareResources(run, binding)) {
			return ErrConflict
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if !canPrepareResources(run, binding) {
			return ErrConflict
		}
		if spec.Main != "" && run.Skill == "" {
			return ErrConflict
		}
		for _, name := range spec.Shared {
			if err := requireFreeResource(&observed, name); err != nil {
				return err
			}
			changes = append(changes, store.Change{Namespace: resourceLeaseNamespace, Key: name, Value: resourceLeaseOwner(owner, id)})
		}
		return nil
	})
	if err != nil || bundle.RunID != "" {
		return bundle, err
	}
	at, err := l.executionMutationTime(run.CreatedAt)
	if err != nil {
		return RunResources{}, err
	}
	bundle = RunResources{ProjectID: owner, RunID: id, ResourceSpec: spec, Token: newID(),
		State: ResourcesCreating, Revision: 1, UpdatedAt: at}
	return l.publishResources(bundle, observed.conditions, changes)
}

// GetRunResources reads durable metadata and verifies its live lease indexes.
// The result says nothing about whether the filesystem is currently intact.
func (l *Local) GetRunResources(owner project.ID, id RunID) (RunResources, error) {
	if !owner.Valid() || !id.Valid() {
		return RunResources{}, ErrInvalid
	}
	var bundle RunResources
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		bundle, err = readRunResources(view, owner, id)
		if err != nil {
			return err
		}
		run, binding, err := readRun(view, owner, id)
		if errors.Is(err, ErrNotFound) {
			// Historical project probes have their own resource rows.
			_, _, err = readProbeRun(view, owner, id)
			return inboxReferenceError(err)
		}
		if err == nil && run.State == RunLaunchIntended && bundle.State != ResourcesReady &&
			requireRunResourceRemoval(view, run, binding.claim) != nil {
			return store.ErrCorrupt
		}
		return inboxReferenceError(err)
	})
	if err != nil {
		return RunResources{}, err
	}
	return bundle, nil
}

// AdvanceRunResources advances one exact journal revision. Only ready may
// enable a subsequent launch attempt. Removal requires either a never-intended
// run or trusted process proof published by its exact managed attempt.
func (l *Local) AdvanceRunResources(owner project.ID, id RunID, revision uint64, state ResourceState, proof *WorktreeIdentity) (RunResources, error) {
	if !owner.Valid() || !id.Valid() || revision == 0 || proof != nil && !validWorktreeIdentity(*proof) {
		return RunResources{}, ErrInvalid
	}
	var observed eligibilityRecords
	var bundle RunResources
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		var err error
		bundle, err = readRunResources(&observed, owner, id)
		if err != nil {
			return err
		}
		run, binding, err := readRun(&observed, owner, id)
		if err != nil {
			return inboxReferenceError(err)
		}
		if bundle.Revision != revision {
			return ErrConflict
		}
		switch state {
		case ResourcesReady:
			if bundle.State == ResourcesCreating && proof != nil && canPrepareResources(run, binding) {
				return nil
			}
		case ResourcesRemoving:
			if bundle.State == ResourcesCreating || bundle.State == ResourcesReady && sameWorktree(bundle.Worktree, proof) {
				return requireRunResourceRemoval(&observed, run, binding.claim)
			}
		case ResourcesReleased:
			if bundle.State == ResourcesRemoving && sameWorktree(bundle.Worktree, proof) {
				return requireRunResourceRemoval(&observed, run, binding.claim)
			}
		}
		return ErrConflict
	})
	if err != nil {
		return RunResources{}, err
	}
	at, err := l.executionMutationTime(bundle.UpdatedAt)
	if err != nil {
		return RunResources{}, err
	}
	bundle.State, bundle.Revision, bundle.UpdatedAt, bundle.Worktree = state, revision+1, at, proof
	var changes []store.Change
	if state == ResourcesReleased {
		for _, name := range bundle.Shared {
			changes = append(changes, store.Change{Namespace: resourceLeaseNamespace, Key: name, Delete: true})
		}
	}
	return l.publishResources(bundle, observed.conditions, changes)
}

// CheckRunResourceRemoval guards workspace inspection/removal. The same check
// also runs inside the journal transition, with exact read conditions.
func (l *Local) CheckRunResourceRemoval(owner project.ID, id RunID) error {
	return l.db.ReadRecords(func(view store.RecordView) error {
		run, binding, err := readRun(view, owner, id)
		if err != nil {
			return err
		}
		return requireRunResourceRemoval(view, run, binding.claim)
	})
}

func requireRunResourceRemoval(db recordGetter, run Run, claim Reservation) error {
	if run.State == RunPrepared {
		if _, err := readHarnessRow(db, run.ProjectID, run.ID); !errors.Is(err, ErrNotFound) {
			return store.ErrCorrupt
		}
		return nil
	}
	if run.HarnessAdapter == "" {
		return ErrConflict
	}
	execution, err := readHarnessExecution(db, run, claim)
	if err != nil {
		return err
	}
	if !execution.CapacityReleased {
		return ErrConflict
	}
	return requireNativeResourceRemoval(db, run, execution)
}

func canPrepareResources(run Run, binding runClaimObservation) bool {
	return run.State == RunPrepared && binding.claim.Revision == 1 && binding.task.Revision == run.TaskRevision
}

func resourceNamespace(owner project.ID) string { return resourceAuditNamespace + "." + string(owner) }

func resourceLeaseOwner(owner project.ID, id RunID) []byte {
	return []byte(string(owner) + "/" + string(id))
}

func sameResourceSpec(a, b ResourceSpec) bool {
	return a.Main == b.Main && a.DataDir == b.DataDir && a.CommonDir == b.CommonDir && a.Commit == b.Commit && slices.Equal(a.Shared, b.Shared)
}

func sameWorktree(a, b *WorktreeIdentity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (l *Local) publishResources(bundle RunResources, conditions []store.Condition, changes []store.Change) (RunResources, error) {
	data, err := json.Marshal(bundle)
	if err != nil {
		return RunResources{}, ErrInvalid
	}
	changes = append(changes, store.Change{Namespace: resourceNamespace(bundle.ProjectID), Key: string(bundle.RunID), Value: data})
	err = l.db.WriteIf(conditions, changes, []store.NewEvent{{Namespace: resourceAuditNamespace, Data: data}})
	if errors.Is(err, store.ErrConflict) {
		return RunResources{}, ErrConflict
	}
	if err != nil {
		return RunResources{}, err
	}
	return bundle, nil
}

func readRunResources(db recordGetter, owner project.ID, id RunID) (RunResources, error) {
	bundle, _, err := read(db, resourceNamespace(owner), string(id), decodeRunResources)
	if err != nil {
		return RunResources{}, err
	}
	if bundle.State != ResourcesReleased {
		for _, name := range bundle.Shared {
			actual, err := db.Get(resourceLeaseNamespace, name)
			if err != nil || !slices.Equal(actual, resourceLeaseOwner(owner, id)) {
				return RunResources{}, store.ErrCorrupt
			}
		}
	}
	return bundle, nil
}

func requireFreeResource(db recordGetter, name string) error {
	value, err := db.Get(resourceLeaseNamespace, name)
	if err != nil || value == nil {
		return err
	}
	ownerPart, runPart, _ := strings.Cut(string(value), "/")
	owner, run := project.ID(ownerPart), RunID(runPart)
	if !owner.Valid() || !run.Valid() {
		return store.ErrCorrupt
	}
	bundle, err := readRunResources(db, owner, run)
	if err != nil || bundle.State == ResourcesReleased || !slices.Contains(bundle.Shared, name) {
		return store.ErrCorrupt
	}
	return ErrConflict
}

func decodeRunResources(namespace, key string, raw []byte) (RunResources, error) {
	var row struct {
		RunResources
		UpdatedAt jsontext.Value `json:"updated_at"`
	}
	bundle := &row.RunResources
	if json.Unmarshal(raw, &row, json.RejectUnknownMembers(true)) != nil || !bundle.ProjectID.Valid() || !bundle.RunID.Valid() ||
		resourceNamespace(bundle.ProjectID) != namespace || string(bundle.RunID) != key || !validID(bundle.Token) ||
		!decodeExecutionTime(row.UpdatedAt, &bundle.UpdatedAt) || !validResourceSpec(bundle.ResourceSpec) ||
		bundle.Worktree != nil && !validWorktreeIdentity(*bundle.Worktree) {
		return RunResources{}, store.ErrCorrupt
	}
	switch bundle.State {
	case ResourcesCreating:
		if bundle.Revision == 1 && bundle.Worktree == nil {
			return *bundle, nil
		}
	case ResourcesReady:
		if bundle.Revision == 2 && bundle.Worktree != nil {
			return *bundle, nil
		}
	case ResourcesRemoving, ResourcesReleased:
		first := uint64(2)
		if bundle.State == ResourcesReleased {
			first++
		}
		if bundle.Revision == first || bundle.Revision == first+1 && bundle.Worktree != nil {
			return *bundle, nil
		}
	}
	return RunResources{}, store.ErrCorrupt
}

func validResourceSpec(spec ResourceSpec) bool {
	if spec.Main != "" && !validResourcePath(spec.Main) || !validResourcePath(spec.DataDir) || !validResourcePath(spec.CommonDir) || !ValidResourceCommit(spec.Commit) ||
		spec.Shared == nil || len(spec.Shared) > maxSharedResources {
		return false
	}
	previous := ""
	for _, name := range spec.Shared {
		if len(name) == 0 || len(name) > 128 || name <= previous || strings.IndexFunc(name, func(ch rune) bool {
			return !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-_.:/", ch))
		}) >= 0 {
			return false
		}
		previous = name
	}
	return true
}

// ValidResourceCommit accepts only full lowercase SHA-1 or SHA-256 object IDs.
func ValidResourceCommit(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	_, err := hex.DecodeString(commit)
	return err == nil && commit == strings.ToLower(commit)
}

func validResourcePath(path string) bool {
	return filepath.IsAbs(path) && path != "/" && filepath.Clean(path) == path && utf8.ValidString(path) && !strings.ContainsRune(path, 0)
}

func validWorktreeIdentity(proof WorktreeIdentity) bool {
	return proof.Checkout.Inode > 0 && proof.Admin.Inode > 0 && proof.Name != "" && proof.Name != "." && proof.Name != ".." &&
		filepath.Base(proof.Name) == proof.Name && !strings.ContainsAny(proof.Name, "\x00\r\n") && utf8.ValidString(proof.Name)
}

// ReleasableRunResources lists runs whose managed attempt finished with
// released capacity while their owned resources are still journaled, for
// example after a daemon restart or a release that failed within its budget.
// Prepared runs that never recorded launch intent are excluded: their
// acquisition may still be about to launch. A card's current continuation
// workspace is excluded as the inline cleanup keeps it for the native handoff.
// The result is advice only; Release repeats every ownership check before
// touching the filesystem.
func (l *Local) ReleasableRunResources(owner project.ID) ([]RunID, error) {
	return l.releasableRunResources(owner, MaxPageSize)
}

func (l *Local) releasableRunResources(owner project.ID, limit int) ([]RunID, error) {
	if !owner.Valid() {
		return nil, ErrInvalid
	}
	namespace := resourceNamespace(owner)
	var ids []RunID
	var fault error
	for after := ""; ; {
		var rows []store.Record
		err := l.db.ReadRecords(func(view store.RecordView) error {
			var err error
			rows, err = view.Scan(namespace, after, limit)
			if err != nil {
				return err
			}
			for _, row := range rows {
				bundle, err := decodeRunResources(namespace, row.Key, row.Value)
				if err != nil {
					fault = errors.Join(fault, err)
					continue
				}
				if bundle.State == ResourcesReleased {
					continue
				}
				run, binding, err := readRun(view, owner, bundle.RunID)
				if errors.Is(err, ErrNotFound) {
					// Historical project probes keep their own resource rows.
					if _, _, probeErr := readProbeRun(view, owner, bundle.RunID); probeErr != nil {
						fault = errors.Join(fault, inboxReferenceError(probeErr))
					}
					continue
				}
				if err != nil {
					fault = errors.Join(fault, err)
					continue
				}
				if run.State != RunLaunchIntended || requireRunResourceRemoval(view, run, binding.claim) != nil {
					continue
				}
				if run.TaskID != "" {
					// The card's current continuation stays for the native handoff.
					_, keep, err := supersededAutopilotWorkspaces(view, owner, run.TaskID, bundle.RunID)
					fault = errors.Join(fault, err)
					if err != nil || keep {
						continue
					}
				}
				ids = append(ids, bundle.RunID)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(rows) < limit {
			return ids, fault
		}
		after = rows[len(rows)-1].Key
	}
}
