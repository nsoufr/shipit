package tracking

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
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
	ErrClaimRunMismatch = fmt.Errorf("%w: the run is not the task's interrupted investigation", ErrConflict)
	// ErrClaimInboxUnresolved means the run's interrupted_run inbox entry is
	// unresolved and the caller did not ask to resolve it in the same act.
	ErrClaimInboxUnresolved = fmt.Errorf("%w: the run's interrupted_run inbox entry is unresolved", ErrConflict)
	// ErrClaimNotHeld means the task has no interrupted investigation whose
	// claim an operator could release.
	ErrClaimNotHeld = fmt.Errorf("%w: no interrupted investigation holds the task's claim", ErrTransition)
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
	return r.ProjectID.Valid() && r.TaskID.Valid() && r.ClaimID.Valid() && r.RunID == runIDForClaim(r.ClaimID) &&
		r.InboxID == InboxID(r.ClaimID) && (ClaimReleaseInput{RunID: r.RunID, Actor: r.Actor, Note: r.Note}).Valid() &&
		r.ReviewedRevision != 0 && r.ReviewedRevision != math.MaxUint64 && r.TaskRevision == r.ReviewedRevision+1 &&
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

// heldInvestigationClaim names the held claim of a task whose interrupted
// investigation has not been released by an operator.
func heldInvestigationClaim(db recordGetter, task Task) error {
	if task.InvestigationFailure == "" {
		return nil
	}
	row, err := readInvestigation(db, task.ProjectID, task.InvestigationFailure)
	if err == nil && row.Outcome == InvestigationInterrupted {
		return ErrInvestigationUnconfirmed
	}
	return nil
}

type claimReleasePlan struct {
	task      Task
	run       Run
	binding   runClaimObservation
	entry     InboxEntry
	resources RunResources
	existing  *ClaimRelease
}

// ReleaseInterruptedClaim records an operator's release of the capacity
// claim held by the task's interrupted investigation. inspect runs outside
// the store transaction with the run's resource journal and returns the
// automatic process check. The task moves from shaping/failed to
// shaping/waiting_for_user, the claim is released, the interrupted_run inbox
// entry is resolved when requested and the record is written, all in one
// transaction. A flow card keeps its explicit position. The owned workspace
// is retained in place. Repeating the same
// input returns the recorded release without inspecting again.
func (l *Local) ReleaseInterruptedClaim(owner project.ID, taskID TaskID, expectedRevision uint64, input ClaimReleaseInput,
	inspect func(RunResources) ProcessCheck) (Task, ClaimRelease, error) {
	if !owner.Valid() || !taskID.Valid() || expectedRevision == 0 || !input.Valid() || inspect == nil {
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
		if err == nil {
			p.task, _, err = readTask(db, owner, taskID)
		}
		return p, err
	}
	p.task, _, err = readTask(db, owner, taskID)
	switch {
	case err != nil:
		return p, err
	case p.task.Revision != expectedRevision || p.task.Revision == math.MaxUint64:
		return p, ErrDecisionRevision
	case !p.task.FlowCard && p.task.InvestigationFailure == "":
		return p, ErrClaimNotHeld
	case !p.task.FlowCard && p.task.InvestigationFailure != input.RunID:
		return p, ErrClaimRunMismatch
	}
	p.run, p.binding, err = readRun(db, owner, input.RunID)
	if err != nil {
		return p, inboxReferenceError(err)
	}
	if p.run.TaskID != taskID {
		return p, ErrClaimNotHeld
	}
	if p.run.Skill == "" {
		row, err := readInvestigation(db, owner, input.RunID)
		if err != nil || row.Outcome != InvestigationInterrupted {
			// A confirmed stop or a run that never launched released its claim.
			return p, errors.Join(ErrClaimNotHeld, inboxReferenceError(err))
		}
	}
	execution, err := readHarnessExecutionWithResources(db, p.run, p.binding.claim, &p.resources)
	if err != nil {
		return p, err
	}
	if p.run.Skill != "" && (execution.CapacityReleased || p.binding.claim.Revision != 1) {
		return p, ErrClaimNotHeld
	}
	p.entry, _, err = read(db, inboxNamespace(owner), string(p.run.ClaimID), decodeInboxEntry)
	if err != nil || p.entry.Kind != InboxInterruptedRun || p.entry.TaskID != taskID ||
		p.binding.claim.Revision != 1 || p.binding.head.Generation == math.MaxUint64 {
		return p, errors.Join(store.ErrCorrupt, err)
	}
	if p.entry.Resolution == nil && !input.ResolveInbox {
		return p, ErrClaimInboxUnresolved
	}
	return p, nil
}

func (l *Local) commitClaimRelease(conditions []store.Condition, p claimReleasePlan, expectedRevision uint64,
	input ClaimReleaseInput, check ProcessCheck) (Task, ClaimRelease, error) {
	task, run := p.task, p.run
	at, err := l.executionMutationTime(task.UpdatedAt, p.binding.head.UpdatedAt, p.entry.UpdatedAt)
	if err != nil {
		return Task{}, ClaimRelease{}, err
	}
	head, claim := releaseReservation(p.binding.head, p.binding.claim, at, input.Actor)
	changes, claimEvent, err := reservationWrite(head, claim, false)
	events := []store.NewEvent{claimEvent}

	event := workflowAudit(task, "workflow."+string(releaseInterruptedInvestigation))
	if task.FlowCard {
		event.Kind = "workflow.interrupted_claim_released"
		event.Actor, event.RunID, event.Summary = input.Actor, input.RunID, input.Note
	} else {
		task = workflowStepResult(task, releaseInterruptedInvestigation, workflowSteps[releaseInterruptedInvestigation].to, task.PR)
	}
	task.Revision++
	task.UpdatedAt = at
	event.Revision, event.At, event.Phase, event.Status, event.PR = task.Revision, at, task.Phase, task.Status, task.PR
	taskRow, taskErr := jsonv2.Marshal(task)
	audit, auditErr := jsonv2.Marshal(event)
	changes = append(changes, store.Change{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: taskRow})
	events = append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})

	release := ClaimRelease{
		ProjectID: task.ProjectID, TaskID: task.ID, RunID: run.ID, ClaimID: run.ClaimID, InboxID: p.entry.ID,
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
	if err = errors.Join(err, taskErr, auditErr, inboxErr, recordErr); err == nil {
		err = l.db.WriteIf(conditions, changes, events)
	}
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			err = ErrConflict
		}
		return Task{}, ClaimRelease{}, err
	}
	return task, release, nil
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
