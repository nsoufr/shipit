package tracking

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const claimReleaseNamespace = "execution.claim_releases"

// Bounds for the operator's note and the reported live processes. The note
// also resolves the interrupted_run inbox entry, which has the same limit.
const (
	maxClaimReleaseNote = 2048
	MaxLiveProcesses    = 32
	maxProcessCommand   = 512
)

// Specific refusals of an interrupted investigation's claim release. Each
// remains a conflict for callers that only distinguish that class.
var (
	// ErrClaimRunMismatch means the named run is not the task's current
	// interrupted investigation.
	ErrClaimRunMismatch = fmt.Errorf("%w: the run does not match the task's interrupted claim", ErrConflict)
	// ErrClaimInboxUnresolved means the run's interrupted_run inbox entry is
	// unresolved and the caller did not ask to resolve it in the same act.
	ErrClaimInboxUnresolved = fmt.Errorf("%w: the run's interrupted_run inbox entry is unresolved", ErrConflict)
	// ErrClaimNotHeld means the task has no interrupted investigation whose
	// claim an operator could release.
	ErrClaimNotHeld = fmt.Errorf("%w: the task has no matching interrupted claim", ErrTransition)
	// ErrClaimReleaseRecorded means a release was already recorded for the
	// run with another revision, actor or note.
	ErrClaimReleaseRecorded = fmt.Errorf("%w: the run's claim release was recorded with other input", ErrConflict)
	// ErrClaimProcessLive means the automatic check found processes in the
	// run's owned workspace and the caller did not confirm releasing anyway.
	ErrClaimProcessLive = fmt.Errorf("%w: processes are running in the run's owned workspace", ErrConflict)
)

// ProcessCheckOutcome is the daemon's automatic inspection of the run's
// owned workspace before an operator releases its claim.
type ProcessCheckOutcome string

const (
	ProcessCheckClear       ProcessCheckOutcome = "clear"
	ProcessCheckLive        ProcessCheckOutcome = "live"
	ProcessCheckUnavailable ProcessCheckOutcome = "unavailable"
)

// LiveProcess is a process observed with its working directory inside the
// run's owned workspace. The run recorded no process identity to compare.
type LiveProcess struct {
	PID     int    `json:"pid"`
	Command string `json:"command,omitempty"`
}

// ProcessCheck records what the daemon observed in Directory, the run's
// Shipit-owned workspace directory.
type ProcessCheck struct {
	Outcome   ProcessCheckOutcome `json:"outcome"`
	Directory string              `json:"directory"`
	Processes []LiveProcess       `json:"processes,omitempty"`
}

// Valid reports whether the check is a complete, bounded observation.
func (c ProcessCheck) Valid() bool {
	if !validResourcePath(c.Directory) || len(c.Processes) > MaxLiveProcesses ||
		(c.Outcome == ProcessCheckLive) == (len(c.Processes) == 0) ||
		c.Outcome != ProcessCheckLive && c.Outcome != ProcessCheckClear && c.Outcome != ProcessCheckUnavailable {
		return false
	}
	for _, process := range c.Processes {
		if process.PID <= 0 || len(process.Command) > maxProcessCommand || !utf8.ValidString(process.Command) {
			return false
		}
	}
	return true
}

// ClaimReleaseInput is an operator's attestation that an interrupted
// investigation's process no longer exists.
type ClaimReleaseInput struct {
	RunID        RunID  `json:"run_id"`
	Actor        string `json:"actor"`
	Note         string `json:"note"`
	ResolveInbox bool   `json:"resolve_inbox,omitzero"`
	ConfirmLive  bool   `json:"confirm_live,omitzero"`
}

// Valid reports whether the input names a run and carries a required note.
func (input ClaimReleaseInput) Valid() bool {
	return input.RunID.Valid() && ValidInboxActor(input.Actor) && validInboxText(input.Note, maxClaimReleaseNote, true)
}

// ClaimRelease is the immutable record of an operator's claim release.
// InboxResolved reports whether this act resolved the interrupted_run entry.
type ClaimRelease struct {
	ProjectID        project.ID   `json:"project_id"`
	TaskID           TaskID       `json:"task_id"`
	RunID            RunID        `json:"run_id"`
	ClaimID          ClaimID      `json:"claim_id"`
	InboxID          InboxID      `json:"inbox_id"`
	Actor            string       `json:"actor"`
	Note             string       `json:"note"`
	ReviewedRevision uint64       `json:"reviewed_revision"`
	TaskRevision     uint64       `json:"task_revision"`
	RecordedAt       time.Time    `json:"recorded_at"`
	ProcessCheck     ProcessCheck `json:"process_check"`
	ConfirmedLive    bool         `json:"confirmed_live,omitzero"`
	InboxResolved    bool         `json:"inbox_resolved,omitzero"`
}

// Valid reports whether the record is internally consistent.
func (r ClaimRelease) Valid() bool {
	return r.ProjectID.Valid() && r.ClaimID.Valid() && r.RunID == runIDForClaim(r.ClaimID) &&
		r.InboxID == InboxID(r.ClaimID) && (ClaimReleaseInput{RunID: r.RunID, Actor: r.Actor, Note: r.Note}).Valid() &&
		(r.TaskID == "" && r.ReviewedRevision == 0 && r.TaskRevision == 0 ||
			r.TaskID.Valid() && r.ReviewedRevision != 0 && r.ReviewedRevision != math.MaxUint64 && r.TaskRevision == r.ReviewedRevision+1) &&
		validInboxTime(r.RecordedAt) && r.ProcessCheck.Valid() && r.ConfirmedLive == (r.ProcessCheck.Outcome == ProcessCheckLive)
}

func decodeClaimRelease(_ string, key string, value []byte) (ClaimRelease, error) {
	var release ClaimRelease
	if jsonv2.Unmarshal(value, &release, inboxDecodeOptions) != nil || !release.Valid() || string(release.RunID) != key {
		return ClaimRelease{}, store.ErrCorrupt
	}
	return release, nil
}

// operatorReleasedClaim reports whether an uncertain attempt's released
// claim is accounted for by the operator's recorded release of that run.
func operatorReleasedClaim(db recordGetter, row HarnessExecution, claim Reservation) bool {
	release, _, err := read(db, claimReleaseNamespace, string(row.RunID), decodeClaimRelease)
	return err == nil && claim.Revision == 2 && release.ProjectID == row.ProjectID && release.ClaimID == claim.ID &&
		release.TaskID == row.TaskID && claim.ReleasedBy == release.Actor && claim.ReleasedAt.Equal(release.RecordedAt)
}

type claimReleasePlan struct {
	task      Task
	run       Run
	binding   runClaimObservation
	entry     InboxEntry
	resources RunResources
	existing  *ClaimRelease
}

// ReleaseInterruptedClaim records a reviewed release of an exact interrupted
// run. Process inspection runs outside the transaction. The audited release
// preserves the card position and workspace, and can resolve its notice
// atomically. Replaying the same request returns the recorded release.
func (l *Local) ReleaseInterruptedClaim(owner project.ID, taskID TaskID, expectedRevision uint64, input ClaimReleaseInput,
	inspect func(RunResources) ProcessCheck) (Task, ClaimRelease, error) {
	if !owner.Valid() || taskID == "" && expectedRevision != 0 || taskID != "" && (!taskID.Valid() || expectedRevision == 0) || !input.Valid() || inspect == nil {
		return Task{}, ClaimRelease{}, ErrInvalid
	}
	var plan claimReleasePlan
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		var err error
		plan, err = observeClaimRelease(&observed, owner, taskID, expectedRevision, input)
		return err
	})
	if err != nil {
		return Task{}, ClaimRelease{}, err
	}
	if plan.existing != nil {
		return plan.task, *plan.existing, nil
	}
	check := inspect(plan.resources)
	switch {
	case !check.Valid():
		return Task{}, ClaimRelease{}, ErrInvalid
	case check.Outcome == ProcessCheckLive && !input.ConfirmLive:
		return Task{}, ClaimRelease{}, ErrClaimProcessLive
	}
	return l.commitClaimRelease(observed.conditions, plan, expectedRevision, input, check)
}

func observeClaimRelease(db *eligibilityRecords, owner project.ID, taskID TaskID, expectedRevision uint64, input ClaimReleaseInput) (claimReleasePlan, error) {
	var p claimReleasePlan
	existing, _, err := read(db, claimReleaseNamespace, string(input.RunID), decodeClaimRelease)
	if !errors.Is(err, ErrNotFound) {
		if err == nil && (existing.ProjectID != owner || existing.TaskID != taskID || existing.ReviewedRevision != expectedRevision ||
			existing.Actor != input.Actor || existing.Note != input.Note) {
			err = ErrClaimReleaseRecorded
		}
		p.existing = &existing
		if err == nil && taskID != "" {
			p.task, _, err = readTask(db, owner, taskID)
		}
		return p, err
	}
	if taskID != "" {
		p.task, _, err = readTask(db, owner, taskID)
		switch {
		case err != nil:
			return p, err
		case p.task.Revision != expectedRevision || p.task.Revision == math.MaxUint64:
			return p, ErrDecisionRevision
		}
		active, err := readActiveReservation(db, owner, taskID)
		if errors.Is(err, ErrNotFound) {
			return p, ErrClaimNotHeld
		}
		if err != nil {
			return p, err
		}
		if runIDForClaim(active.claim.ID) != input.RunID {
			return p, ErrClaimRunMismatch
		}
	}
	p.run, p.binding, err = readRun(db, owner, input.RunID)
	if err != nil {
		return p, inboxReferenceError(err)
	}
	if p.run.State != RunLaunchIntended || p.run.HarnessAdapter == "" || p.run.TaskID != taskID ||
		p.binding.active.ID != p.run.ClaimID || taskID == "" && p.run.Skill == "" {
		return p, ErrClaimNotHeld
	}
	// The exact active reservation above is revision one. The harness
	// reader rejects a completed execution still paired with that claim.
	if _, err = readHarnessExecutionWithResources(db, p.run, p.binding.claim, &p.resources); err != nil {
		return p, err
	}
	p.entry, _, err = read(db, inboxNamespace(owner), string(p.run.ClaimID), decodeInboxEntry)
	if err != nil || !isRunInterruption(p.entry, p.run) || p.binding.head.Generation == math.MaxUint64 {
		return p, errors.Join(store.ErrCorrupt, err)
	}
	if p.entry.Resolution == nil && !input.ResolveInbox {
		return p, ErrClaimInboxUnresolved
	}
	return p, nil
}

// The release fences every record it observed except the shared reservation
// counters, which any claim in any project advances. It applies its own
// decrement to the counters current at commit instead, so an unrelated
// reservation neither refuses the release nor loses its count.
func (l *Local) commitClaimRelease(conditions []store.Condition, p claimReleasePlan, expectedRevision uint64,
	input ClaimReleaseInput, check ProcessCheck) (Task, ClaimRelease, error) {
	at, err := l.executionMutationTime(p.task.UpdatedAt, p.binding.head.UpdatedAt, p.entry.UpdatedAt)
	if err != nil {
		return Task{}, ClaimRelease{}, err
	}
	own := slices.DeleteFunc(slices.Clone(conditions), func(c store.Condition) bool {
		return c.Namespace == reservationHeadNamespace && c.Key == reservationHeadKey
	})
	var task Task
	var release ClaimRelease
	err = l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if err := view.CheckConditions(own); err != nil {
			return nil, nil, err
		}
		// The fenced active claim is still counted in the current head.
		head, _, err := readReservationHead(view)
		if err != nil || head.Active == 0 || head.Generation == math.MaxUint64 {
			return nil, nil, errors.Join(store.ErrCorrupt, err)
		}
		var changes []store.Change
		var events []store.NewEvent
		task, release, changes, events, err = claimReleaseWrite(p, head, laterTime(at, head.UpdatedAt), expectedRevision, input, check)
		return changes, events, err
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			err = ErrConflict
		}
		return Task{}, ClaimRelease{}, err
	}
	return task, release, nil
}

func claimReleaseWrite(p claimReleasePlan, current reservationHead, at time.Time, expectedRevision uint64,
	input ClaimReleaseInput, check ProcessCheck) (Task, ClaimRelease, []store.Change, []store.NewEvent, error) {
	task, run := p.task, p.run
	head, claim := releaseReservation(current, p.binding.claim, at, input.Actor)
	changes, claimEvent, err := reservationWrite(head, claim, false)
	events := []store.NewEvent{claimEvent}

	var taskErr, auditErr error
	if task.ID != "" {
		var taskRow, audit []byte
		event := workflowAudit(task, "workflow.interrupted_claim_released")
		event.Actor, event.RunID, event.Summary = input.Actor, input.RunID, input.Note
		task.Revision++
		task.UpdatedAt = at
		event.Revision, event.At, event.Phase, event.Status, event.PR = task.Revision, at, task.Phase, task.Status, task.PR
		taskRow, taskErr = jsonv2.Marshal(task)
		audit, auditErr = jsonv2.Marshal(event)
		changes = append(changes, store.Change{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: taskRow})
		events = append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})

	}
	release := ClaimRelease{
		ProjectID: run.ProjectID, TaskID: task.ID, RunID: run.ID, ClaimID: run.ClaimID, InboxID: p.entry.ID,
		Actor: input.Actor, Note: input.Note, ReviewedRevision: expectedRevision, TaskRevision: task.Revision,
		RecordedAt: at, ProcessCheck: check, ConfirmedLive: check.Outcome == ProcessCheckLive,
		InboxResolved: p.entry.Resolution == nil,
	}
	var inboxErr error
	if release.InboxResolved {
		entry := p.entry
		entry.Revision++
		entry.UpdatedAt = at
		entry.Resolution = &InboxResolution{
			InboxResolutionInput: InboxResolutionInput{Actor: input.Actor, Disposition: InboxAcknowledged, Note: input.Note},
			At:                   at, Revision: entry.Revision,
		}
		var change store.Change
		var resolved store.NewEvent
		change, resolved, inboxErr = inboxWrite(entry, "inbox.resolved")
		changes, events = append(changes, change), append(events, resolved)
	}
	record, recordErr := jsonv2.Marshal(release)
	changes = append(changes, store.Change{Namespace: claimReleaseNamespace, Key: string(run.ID), Value: record})
	events = append(events, store.NewEvent{Namespace: claimReleaseNamespace, Data: record})
	// Encoding these validated scalar records cannot fail in practice.
	return task, release, changes, events, errors.Join(err, taskErr, auditErr, inboxErr, recordErr)
}

// GetClaimRelease reads the operator's recorded release of a run's claim.
func (l *Local) GetClaimRelease(owner project.ID, id RunID) (ClaimRelease, error) {
	if !owner.Valid() || !id.Valid() {
		return ClaimRelease{}, ErrInvalid
	}
	release, _, err := read(l.db, claimReleaseNamespace, string(id), decodeClaimRelease)
	if err == nil && release.ProjectID != owner {
		return ClaimRelease{}, ErrNotFound
	}
	return release, err
}
