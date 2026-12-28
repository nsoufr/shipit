package tracking

import (
	json "encoding/json/v2"
	"errors"
	"math"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// ErrReservationCapacity means an effective project or global limit was reached.
var ErrReservationCapacity = errors.New("execution reservation capacity reached")

// ClaimID identifies an independent reservation lifecycle.
type ClaimID string

func (id ClaimID) Valid() bool { return validID(string(id)) }

// Reservation records a task slot and its immutable subject. A reservation
// grants no workflow authority and carries no information about a process.
type Reservation struct {
	Autopilot    autopilotClaim `json:"autopilot,omitzero"`
	ID           ClaimID        `json:"id"`
	ProjectID    project.ID     `json:"project_id"`
	TaskID       TaskID         `json:"task_id"`
	TaskRevision uint64         `json:"task_revision"`
	Revision     uint64         `json:"revision"`
	ReservedAt   time.Time      `json:"reserved_at"`
	ReleasedAt   time.Time      `json:"released_at,omitzero"`
	// The stage that the retired fixed workflow reserved the task for. No new
	// claim has one, and the release of an old claim keeps it.
	TAD           bool   `json:"tad,omitempty"`
	QACorrectness bool   `json:"qa_correctness,omitempty"`
	QASpecialized string `json:"qa_specialized,omitempty"`

	ReleasedBy string `json:"released_by,omitempty"`
}

func (r Reservation) qaStage() bool { return r.QACorrectness || r.QASpecialized != "" }

// reservable reports whether the claim's stage took a task in this position.
func (r Reservation) reservable(task Task) bool {
	switch {
	case r.TAD:
		return true
	case r.qaStage():
		return task.Phase == PhaseQA && task.Status == StatusRunning
	default:
		return task.Status == StatusQueued
	}
}

// Reservations binds a local store to the owning runtime's configuration
// snapshot. Only admission uses the limits from that snapshot.
type Reservations struct {
	local    *Local
	settings config.Config
}

func (l *Local) Reservations(settings config.Config) *Reservations {
	return &Reservations{local: l, settings: settings}
}

// Reserve allocates one slot for a queued task at the exact revision. Full
// workflow eligibility and orchestration are responsibilities of the caller.
func (r *Reservations) Reserve(owner project.ID, id TaskID, revision uint64) (Reservation, error) {
	if !id.Valid() || revision == 0 {
		return Reservation{}, ErrInvalid
	}
	limits, err := r.limits(owner)
	if err != nil {
		return Reservation{}, err
	}

	var admission reservationAdmission
	err = r.local.db.ReadRecords(func(view store.RecordView) error {
		control, checked, err := readProjectExecution(view, owner)
		if err != nil {
			return err
		}
		observed := eligibilityRecords{view: view, conditions: checked}
		task, _, err := readStoredTask(&observed, owner, id, decodeReservationTask)
		if err != nil {
			return err
		}
		if control.State != ExecutionEnabled || task.Revision != revision || task.Status != StatusQueued || task.Stopped {
			return ErrConflict
		}
		admission, err = readReservationAdmission(view, control, task, observed.conditions, limits)
		return err
	})
	if err != nil {
		return Reservation{}, err
	}
	return r.publishAdmission(&admission)
}

type reservationLimits struct {
	project uint64
	global  uint64
}

func (r *Reservations) limits(owner project.ID) (reservationLimits, error) {
	if !owner.Valid() {
		return reservationLimits{}, ErrInvalid
	}
	settings, _ := r.settings.Project(owner)
	projectLimit, global := settings.Concurrency, r.settings.GlobalLimit()
	if global < 0 || projectLimit <= 0 {
		return reservationLimits{}, ErrInvalid
	}
	return reservationLimits{project: uint64(projectLimit), global: uint64(global)}, nil
}

type reservationAdmission struct {
	head        reservationHead
	priorHead   []byte
	controlTime time.Time
	task        Task
	conditions  []store.Condition
	autopilot   autopilotClaim
}

func readReservationAdmission(view store.RecordView, control ExecutionControl, task Task, conditions []store.Condition, limits reservationLimits) (reservationAdmission, error) {
	head, priorHead, err := readReservationHead(view)
	if err != nil {
		return reservationAdmission{}, err
	}
	// Only the first effective enable bounds existing claims in this project.
	var firstEnabledAt time.Time
	if control.Revision == 1 {
		firstEnabledAt = control.UpdatedAt
	}
	usage, err := readReservationUsage(view, head, task.ProjectID, task.ID, firstEnabledAt)
	if err != nil {
		return reservationAdmission{}, err
	}
	if usage.task != "" || head.Generation == math.MaxUint64 {
		return reservationAdmission{}, ErrConflict
	}
	if usage.project >= limits.project || limits.global > 0 && head.Active >= limits.global {
		return reservationAdmission{}, ErrReservationCapacity
	}
	return reservationAdmission{
		head: head, priorHead: priorHead, task: task, controlTime: control.UpdatedAt, conditions: conditions,
	}, nil
}

func (r *Reservations) publishAdmission(admission *reservationAdmission) (Reservation, error) {
	head, task := admission.head, admission.task
	at, err := r.local.executionMutationTime(head.UpdatedAt, task.UpdatedAt, admission.controlTime)
	if err != nil {
		return Reservation{}, err
	}
	head.Active++
	head.Generation++
	head.UpdatedAt = at
	var reset CardReceipt
	// Explicit phase invocations carry no retry policy and a manual trigger
	// starts a new series. End a pending series in the same transaction as
	// its replacement claim.
	a := admission.autopilot
	if task.Retry.Attempt > 0 && a.Phase != "" && (a.Retry == (retryPolicy{}) || a.Manual) {
		if task.Revision == math.MaxUint64 {
			return Reservation{}, ErrConflict
		}
		actor, summary := autopilotActor, "Explicit phase run replaced pending retry."
		if a.Manual {
			actor, summary = a.Actor, "Manual run replaced pending retry."
		}
		reset = cardPosition(task, task.Phase, task.Status, "task.retry_reset", actor, summary, "", at)
		reset.Task.Retry = AutopilotRetry{}
		task = reset.Task
	}
	claim := Reservation{
		ID: ClaimID(newID()), ProjectID: task.ProjectID, TaskID: task.ID, TaskRevision: task.Revision, Revision: 1, ReservedAt: at,
		Autopilot: admission.autopilot,
	}
	claim, err = r.publish(head, admission.priorHead, claim, nil, admission.conditions, reset)
	if err == nil {
		admission.task = task
	}
	return claim, err
}

// Release relinquishes the slot of one exact claim. A repeat at its current
// released revision returns the stored record without writing. Managed harness
// attempts release capacity only with the runner's terminal proof.
func (r *Reservations) Release(owner project.ID, id ClaimID, revision uint64, actor string) (Reservation, error) {
	if !owner.Valid() || !id.Valid() || revision == 0 || !ValidInboxActor(actor) {
		return Reservation{}, ErrInvalid
	}

	var head reservationHead
	var claim Reservation
	var priorHead, priorClaim []byte
	var observed eligibilityRecords
	observe := func(view store.RecordView) error {
		var err error
		claim, priorClaim, err = readClaim(view, owner, id)
		if err != nil {
			return err
		}
		if claim.Revision != revision || claim.TAD && revision == 1 {
			return ErrConflict
		}
		head, priorHead, err = readReservationHead(view)
		if err != nil {
			return err
		}
		if err := validateClaimReferences(view, head, claim); err != nil {
			return err
		}
		if revision == 2 {
			active, err := validateClaimOwnership(view, head, claim)
			if err != nil {
				return err
			}
			seen := reservationObservation{released: 1, latest: claim.ReleasedAt}
			if active.ID != "" {
				seen.active = 1
				seen.noteMutation(active.ReservedAt)
			}
			return seen.validate(head)
		}
		observed = eligibilityRecords{view: view}
		runID := runIDForClaim(claim.ID)
		managed, err := observed.Get(harnessNamespace(owner), string(runID))
		if err != nil || managed != nil {
			return errors.Join(ErrConflict, err)
		}
		run, _, err := read(view, runNamespace(owner), string(runID), decodeRun)
		if err == nil && run.HarnessAdapter != "" {
			return store.ErrCorrupt
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		usage, err := readReservationUsage(view, head, owner, claim.activeSubject(), time.Time{})
		if err != nil {
			return err
		}
		if usage.task != id {
			return store.ErrCorrupt
		}
		if head.Generation == math.MaxUint64 {
			return ErrConflict
		}
		return nil
	}
	if err := r.local.db.ReadRecords(observe); err != nil {
		return Reservation{}, err
	}
	if revision == 2 {
		return claim, nil
	}

	at, err := r.local.executionMutationTime(head.UpdatedAt)
	if err != nil {
		return Reservation{}, err
	}
	next, released := releaseReservation(head, claim, at, actor)
	released, err = r.publish(next, priorHead, released, priorClaim, observed.conditions, CardReceipt{})
	if !errors.Is(err, ErrConflict) || claim.Autopilot.Phase == "" {
		return released, err
	}

	// Independent reservation changes can race with prepared-run cleanup.
	// Recheck the exact claim under the writer so the shared head cannot
	// change again before publication. The clock was sampled before locking.
	err = r.local.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if err := observe(view); err != nil {
			return nil, nil, err
		}
		next, released = releaseReservation(head, claim, laterTime(at, head.UpdatedAt), actor)
		changes, event, err := reservationWrite(next, released, false)
		return changes, []store.NewEvent{event}, err
	})
	if err != nil {
		return Reservation{}, err
	}
	return released, nil
}

func releaseReservation(head reservationHead, claim Reservation, at time.Time, actor string) (reservationHead, Reservation) {
	head.Active--
	head.Generation++
	head.UpdatedAt = at
	claim.Revision, claim.ReleasedAt, claim.ReleasedBy = 2, at, actor
	return head, claim
}

func (l *Local) executionMutationTime(previous ...time.Time) (time.Time, error) {
	at := l.now().UTC()
	if !validInboxTime(at) {
		return time.Time{}, ErrInvalid
	}
	for _, candidate := range previous {
		if candidate.After(at) {
			at = candidate.UTC()
		}
	}
	return at, nil
}

func (r *Reservations) publish(head reservationHead, priorHead []byte, claim Reservation, priorClaim []byte, conditions []store.Condition, reset CardReceipt) (Reservation, error) {
	changes, event, err := reservationWrite(head, claim, priorHead == nil)
	if err != nil {
		return Reservation{}, err
	}
	var priorActive, priorFormat, priorIdentity []byte
	if claim.Revision == 2 {
		priorActive = []byte(claim.ID)
		priorIdentity = []byte(claim.ProjectID)
	}
	if priorHead != nil {
		priorFormat = []byte(reservationFormat)
	}
	// Every membership change advances this retained head. The original
	// bytes fence phantoms even when competing writes restore the count.
	conditions = append(conditions,
		store.Condition{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Expected: priorHead},
		store.Condition{Namespace: reservationHeadNamespace, Key: reservationFormatKey, Expected: priorFormat},
		store.Condition{Namespace: reservationNamespace(claim.ProjectID), Key: string(claim.ID), Expected: priorClaim},
		store.Condition{Namespace: reservationIdentityNamespace, Key: string(claim.ID), Expected: priorIdentity},
		store.Condition{Namespace: reservationActiveNamespace, Key: reservationActiveKey(claim.ProjectID, claim.activeSubject()), Expected: priorActive},
	)
	events := []store.NewEvent{event}
	if reset.Task.ID != "" {
		change, _ := recordWrite(taskNamespace(claim.ProjectID), string(claim.TaskID), reset.Task)
		_, audit := recordWrite(auditNamespace, string(claim.TaskID), reset.Audit)
		changes = append(changes, change)
		events = append(events, audit)
	}
	err = r.local.db.WriteIf(conditions, changes, events)
	if errors.Is(err, store.ErrConflict) {
		return Reservation{}, ErrConflict
	}
	if err != nil {
		return Reservation{}, err
	}
	return claim, nil
}

func reservationWrite(head reservationHead, claim Reservation, initialize bool) ([]store.Change, store.NewEvent, error) {
	claimNS := reservationNamespace(claim.ProjectID)
	activeKey := reservationActiveKey(claim.ProjectID, claim.activeSubject())
	activeRow := store.Change{Namespace: reservationActiveNamespace, Key: activeKey, Value: []byte(claim.ID)}
	kind := "reserved"
	if claim.Revision == 2 {
		kind = "released"
		activeRow.Value, activeRow.Delete = nil, true
	}
	data, dataErr := json.Marshal(reservationRecord{Kind: kind, Reservation: claim})
	headData, headErr := json.Marshal(head)
	if dataErr != nil || headErr != nil {
		return nil, store.NewEvent{}, ErrInvalid
	}
	changes := []store.Change{
		{Namespace: reservationHeadNamespace, Key: reservationHeadKey, Value: headData},
		{Namespace: claimNS, Key: string(claim.ID), Value: data},
		activeRow,
	}
	if claim.Revision == 1 {
		changes = append(changes, store.Change{Namespace: reservationIdentityNamespace, Key: string(claim.ID), Value: []byte(claim.ProjectID)})
	}
	if initialize {
		changes = append(changes, store.Change{Namespace: reservationHeadNamespace, Key: reservationFormatKey, Value: []byte(reservationFormat)})
	}
	return changes, store.NewEvent{Namespace: reservationAuditNamespace, Data: data}, nil
}

// ActiveForTask finds the current reservation in the task's project scope.
func (r *Reservations) ActiveForTask(owner project.ID, id TaskID) (Reservation, error) {
	if !owner.Valid() || !id.Valid() {
		return Reservation{}, ErrInvalid
	}
	var observed activeReservationObservation
	err := r.local.db.ReadRecords(func(view store.RecordView) error {
		var err error
		observed, err = readActiveReservation(view, owner, id)
		return err
	})
	if err != nil {
		return Reservation{}, err
	}
	return observed.claim, nil
}

// List reads a bounded project page of current and released claims.
func (r *Reservations) List(owner project.ID, request PageRequest) (Page[Reservation], error) {
	var page Page[Reservation]
	err := r.local.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readProject(view, owner); err != nil {
			return err
		}
		head, _, err := readReservationHead(view)
		if err != nil {
			return err
		}
		// Multiple rows can resolve the same active claim, even outside the page.
		activeIDs := make(map[ClaimID]struct{})
		releasedByTask := make(map[TaskID][]Reservation)
		var seen reservationObservation
		page, err = list(view, reservationNamespace(owner), request, validID,
			func(namespace, key string, value []byte) (Reservation, error) {
				claim, err := decodeReservation(namespace, key, value)
				if err != nil {
					return Reservation{}, err
				}
				if err := validateClaimReferences(view, head, claim); err != nil {
					return Reservation{}, err
				}
				active, err := validateClaimOwnership(view, head, claim)
				if err != nil {
					return Reservation{}, err
				}
				if active.ID != "" {
					activeIDs[active.ID] = struct{}{}
					seen.noteMutation(active.ReservedAt)
				}
				if claim.Revision == 2 {
					// Page order follows claim IDs, so either chronological order may fit.
					previous := releasedByTask[claim.activeSubject()]
					for _, other := range previous {
						if !reservationPrecedes(other, claim) && !reservationPrecedes(claim, other) {
							return Reservation{}, store.ErrCorrupt
						}
					}
					releasedByTask[claim.activeSubject()] = append(previous, claim)
					seen.released++
					seen.noteMutation(claim.ReleasedAt)
				}
				return claim, nil
			})
		if err != nil {
			return err
		}
		seen.active = uint64(len(activeIDs))
		return seen.validate(head)
	})
	if err != nil {
		return Page[Reservation]{}, err
	}
	return page, nil
}
