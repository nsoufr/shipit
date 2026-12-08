package tracking

import (
	json "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	nativeAudit         = "execution.native_sessions"
	nativeLeases        = nativeAudit + ".leases"
	MaxNativeCandidates = 32
)

var (
	ErrNativeMissing     = errors.New("no verified native continuation for this task and run")
	ErrNativeAmbiguous   = errors.New("multiple native continuations; inspect session status and specify --run-id")
	ErrNativeUnsupported = errors.New("recorded adapter does not support native continuation")
	ErrNativeInvalid     = errors.New("recorded native continuation has an invalid session ID or context")
	ErrNativeWorkspace   = errors.New("native continuation requires its original ready worktree")
	ErrNativeBusy        = errors.New("native session ownership is held; inspect session status")
)

type NativeTarget struct {
	ProjectID        project.ID `json:"project_id"`
	TaskID           TaskID     `json:"task_id"`
	RunID            RunID      `json:"run_id"`
	Adapter          string     `json:"adapter"`
	SessionID        string     `json:"session_id"`
	ResourceRevision uint64     `json:"resource_revision"`
}

func (t NativeTarget) Valid() bool {
	return t.ProjectID.Valid() && t.TaskID.Valid() && t.RunID.Valid() &&
		harness.IsNativeAdapter(t.Adapter) && harness.NativeSessionID(t.SessionID) == t.SessionID &&
		t.SessionID != "" && t.ResourceRevision == 2
}

func (t NativeTarget) key() string { return t.Adapter + "/" + t.SessionID }

type NativeSessionState string

const (
	NativeLaunchIntended NativeSessionState = "launch_intended"
	NativeStartFailed    NativeSessionState = "start_failed"
	NativeExited         NativeSessionState = "exited"
	NativeUncertain      NativeSessionState = "uncertain"
)

// NativeSession tracks one deliberate human handoff. It has no workflow authority.
type NativeSession struct {
	NativeTarget
	AttemptID  string             `json:"attempt_id"`
	State      NativeSessionState `json:"state"`
	IntendedAt time.Time          `json:"intended_at"`
	FinishedAt time.Time          `json:"finished_at,omitzero"`
	ExitCode   *int               `json:"exit_code,omitempty"`
}

func (s NativeSession) Held() bool {
	return s.State == NativeLaunchIntended || s.State == NativeUncertain
}

func (s NativeSession) Valid() bool {
	if !s.NativeTarget.Valid() || !validID(s.AttemptID) || !validInboxTime(s.IntendedAt) {
		return false
	}
	if s.State == NativeLaunchIntended {
		return s.FinishedAt.IsZero() && s.ExitCode == nil
	}
	return validInboxTime(s.FinishedAt) && !s.FinishedAt.Before(s.IntendedAt) && validNativeExit(s.State, s.ExitCode)
}

func validNativeExit(state NativeSessionState, code *int) bool {
	switch state {
	case NativeStartFailed:
		return code == nil
	case NativeExited, NativeUncertain:
		return (state == NativeUncertain && code == nil) || (code != nil && *code >= -1 && *code <= 255)
	default:
		return false
	}
}

type NativeStatus struct {
	ProjectID      project.ID     `json:"project_id"`
	TaskID         TaskID         `json:"task_id"`
	Candidates     []RunID        `json:"candidate_runs"`
	MoreCandidates bool           `json:"more_candidates,omitempty"`
	Last           *NativeSession `json:"last_attempt,omitempty"`
}

func (s NativeStatus) Valid() bool {
	if !s.ProjectID.Valid() || !s.TaskID.Valid() || s.Candidates == nil || len(s.Candidates) > MaxNativeCandidates ||
		(s.MoreCandidates && len(s.Candidates) != MaxNativeCandidates) || !slices.IsSorted(s.Candidates) {
		return false
	}
	for i, id := range s.Candidates {
		if !id.Valid() || (i > 0 && id == s.Candidates[i-1]) {
			return false
		}
	}
	return s.Last == nil || s.Last.Valid() && s.Last.ProjectID == s.ProjectID && s.Last.TaskID == s.TaskID
}

func (l *Local) GetNativeStatus(owner project.ID, id TaskID) (NativeStatus, error) {
	status := NativeStatus{ProjectID: owner, TaskID: id, Candidates: []RunID{}}
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readTask(view, owner, id); err != nil {
			return err
		}
		last, err := readNativeSession(view, owner, id)
		if err != nil {
			return err
		}
		status.Last = last
		return eachNativeAttempt(view, owner, id, func(row HarnessExecution) (bool, error) {
			run := row.RunID
			_, _, err := selectableNativeTarget(view, owner, id, run)
			if skippableNativeTarget(err) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if len(status.Candidates) == MaxNativeCandidates {
				status.MoreCandidates = true
				return true, nil
			}
			status.Candidates = append(status.Candidates, run)
			return false, nil
		})
	})
	return status, err
}

// NativeOpenReview binds a foreground handoff to the displayed task and prior attempt.
type NativeOpenReview struct {
	TaskRevision uint64 `json:"task_revision"`
	LastAttempt  string `json:"last_attempt,omitempty"`
}

func (r NativeOpenReview) Valid() bool {
	return r.TaskRevision != 0 && (r.LastAttempt == "" || validID(r.LastAttempt))
}

func (r NativeOpenReview) matches(task Task, last *NativeSession) bool {
	attempt := ""
	if last != nil {
		attempt = last.AttemptID
	}
	return r.TaskRevision == task.Revision && r.LastAttempt == attempt
}

type nativeSelection struct {
	target NativeTarget
	bundle RunResources
	last   *NativeSession
}

func (l *Local) FindNativeTarget(owner project.ID, task TaskID, run RunID) (NativeTarget, RunResources, error) {
	return l.FindReviewedNativeTarget(owner, task, run, nil)
}

func (l *Local) FindReviewedNativeTarget(owner project.ID, task TaskID, run RunID, review *NativeOpenReview) (NativeTarget, RunResources, error) {
	var selection nativeSelection
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		selection, err = selectNativeTarget(&eligibilityRecords{view: view}, owner, task, run, review)
		return err
	})
	return selection.target, selection.bundle, err
}

func selectNativeTarget(records *eligibilityRecords, owner project.ID, task TaskID, run RunID, review *NativeOpenReview) (nativeSelection, error) {
	current, _, err := readTask(records, owner, task)
	if err != nil {
		return nativeSelection{}, err
	}
	last, err := readNativeSession(records, owner, task)
	if err != nil {
		return nativeSelection{}, err
	}
	if last != nil && last.Held() {
		return nativeSelection{}, ErrNativeBusy
	}
	if review != nil && !review.matches(current, last) {
		return nativeSelection{}, ErrConflict
	}
	// The reservation observation fences new managed attempts and eligibility
	// phantoms between this scan and the native launch commit.
	active, err := readActiveReservation(records, owner, task)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nativeSelection{}, err
	}
	if active.claim.ID != "" {
		run, _, err := readRun(records, owner, runIDForClaim(active.claim.ID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nativeSelection{}, err
		}
		if run.TAD || active.claim.TAD {
			return nativeSelection{}, ErrNativeBusy
		}
	}
	baseline, err := readLatestQABaseline(records, owner, task)
	if err != nil || baseline.RunID != "" && baseline.Outcome == "" {
		return nativeSelection{}, errors.Join(ErrNativeBusy, err)
	}
	qaReview, err := readLatestQAStage(records, owner, task, true)
	if err != nil || qaReview.RunID != "" && qaReview.Outcome == "" {
		return nativeSelection{}, errors.Join(ErrNativeBusy, err)
	}
	pending, err := pendingSpecializedQA(records, owner, task)
	if err != nil || pending {
		return nativeSelection{}, errors.Join(ErrNativeBusy, err)
	}
	selected := nativeSelection{last: last}
	if run != "" {
		selected.target, selected.bundle, err = selectableNativeTarget(records, owner, task, run)
		return selected, err
	}
	unavailable := ErrNativeMissing
	err = eachNativeAttempt(records.view, owner, task, func(row HarnessExecution) (bool, error) {
		candidate, workspace, err := selectableNativeTarget(records, owner, task, row.RunID)
		if skippableNativeTarget(err) {
			if !errors.Is(err, ErrNativeMissing) {
				unavailable = err
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if selected.target != (NativeTarget{}) {
			return false, ErrNativeAmbiguous
		}
		selected.target, selected.bundle = candidate, workspace
		return false, nil
	})
	if err == nil && selected.target == (NativeTarget{}) {
		err = unavailable
	}
	return selected, err
}

func skippableNativeTarget(err error) bool {
	return errors.Is(err, ErrNativeMissing) || errors.Is(err, ErrNativeUnsupported) ||
		errors.Is(err, ErrNativeInvalid) || errors.Is(err, ErrNativeWorkspace)
}

func eachNativeAttempt(view store.RecordView, owner project.ID, task TaskID, visit func(HarnessExecution) (bool, error)) error {
	const pageSize = 64
	var after string
	for {
		rows, err := view.Scan(harnessNamespace(owner), after, pageSize)
		if err != nil {
			return err
		}
		for _, record := range rows {
			row, err := decodeHarnessRow(harnessNamespace(owner), record.Key, record.Value)
			if err != nil {
				return err
			}
			if row.TaskID == task {
				done, err := visit(row)
				if done || err != nil {
					return err
				}
			}
		}
		if len(rows) < pageSize {
			return nil
		}
		after = rows[len(rows)-1].Key
	}
}

// CheckFreshQASession rejects a continuation already reported by another run of this task.
func (l *Local) CheckFreshQASession(run Run, continuation string) error {
	session := harness.NativeSessionID(continuation)
	if session == "" {
		return ErrNativeInvalid
	}
	return l.db.ReadRecords(func(view store.RecordView) error {
		return eachNativeAttempt(view, run.ProjectID, run.TaskID, func(row HarnessExecution) (bool, error) {
			if row.RunID == run.ID {
				return false, nil
			}
			if row.Adapter == run.HarnessAdapter && row.Completion != nil && row.Completion.Result != nil &&
				harness.NativeSessionID(row.Completion.Result.Continuation.SessionID) == session {
				return false, ErrNativeBusy
			}
			return false, nil
		})
	})
}

func selectableNativeTarget(db recordGetter, owner project.ID, task TaskID, id RunID) (NativeTarget, RunResources, error) {
	return nativeTarget(db, owner, task, id, true)
}

func nativeTarget(db recordGetter, owner project.ID, task TaskID, id RunID, requirePublication bool) (NativeTarget, RunResources, error) {
	run, binding, err := readRun(db, owner, id)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && (run.TaskID != task || run.HarnessAdapter == "" || run.TAD):
		return NativeTarget{}, RunResources{}, ErrNativeMissing
	case err != nil:
		return NativeTarget{}, RunResources{}, err
	}
	var bundle RunResources
	row, err := readHarnessExecutionWithResources(db, run, binding.claim, &bundle)
	if err != nil {
		return NativeTarget{}, RunResources{}, err
	}
	if !harness.IsNativeAdapter(row.Adapter) {
		return NativeTarget{}, RunResources{}, ErrNativeUnsupported
	}
	if !row.CapacityReleased || row.Completion.Result == nil || row.Completion.Result.Continuation.SessionID == "" {
		return NativeTarget{}, RunResources{}, ErrNativeMissing
	}
	continuation := row.Completion.Result.Continuation
	normalized := harness.NativeSessionID(continuation.SessionID)
	if normalized == "" || continuation.Context != "" {
		return NativeTarget{}, RunResources{}, ErrNativeInvalid
	}
	if bundle.State != ResourcesReady {
		return NativeTarget{}, RunResources{}, ErrNativeWorkspace
	}
	if requirePublication && run.Investigation {
		investigation, err := readInvestigation(db, owner, id)
		if err != nil || investigation.Outcome != InvestigationHandoff {
			return NativeTarget{}, RunResources{}, errors.Join(ErrNativeMissing, err)
		}
		if err := validateInvestigationHandoff(db, run, binding.task, investigation, row); err != nil {
			return NativeTarget{}, RunResources{}, err
		}
	} else if requirePublication && run.Build {
		build, err := readBuild(db, owner, id)
		if err != nil || build.Outcome == "" {
			return NativeTarget{}, RunResources{}, errors.Join(ErrNativeMissing, err)
		}
	}
	if requirePublication && run.qaStage() {
		baseline, err := readRunQAStage(db, run)
		if err != nil || baseline.Outcome == "" {
			return NativeTarget{}, RunResources{}, errors.Join(ErrNativeMissing, err)
		}
	}
	return NativeTarget{owner, task, id, row.Adapter, normalized, row.ResourceRevision}, bundle, nil
}

// NativeLaunch is the in-memory grant to launch exactly once and finish the
// same attempt. Neither an IPC reply nor a read can reconstruct the grant.
type NativeLaunch struct{ session NativeSession }

func (l *Local) RecordNativeLaunch(target NativeTarget, explicit RunID) (NativeLaunch, error) {
	return l.RecordReviewedNativeLaunch(target, explicit, nil)
}

func (l *Local) RecordReviewedNativeLaunch(target NativeTarget, explicit RunID, review *NativeOpenReview) (NativeLaunch, error) {
	if !target.Valid() || (explicit != "" && explicit != target.RunID) {
		return NativeLaunch{}, ErrInvalid
	}
	var records eligibilityRecords
	var previous *NativeSession
	err := l.db.ReadRecords(func(view store.RecordView) error {
		records.view = view
		selection, err := selectNativeTarget(&records, target.ProjectID, target.TaskID, explicit, review)
		if err != nil {
			return err
		}
		if selection.target != target {
			return ErrConflict
		}
		previous = selection.last
		if held, err := readNativeLease(&records, target.key()); err != nil || held != nil {
			if err != nil {
				return err
			}
			return ErrNativeBusy
		}
		return checkNativeLeaseAbsent(view, target.key())
	})
	if err != nil {
		return NativeLaunch{}, err
	}
	at, err := l.executionMutationTime()
	if err != nil {
		return NativeLaunch{}, err
	}
	if previous != nil {
		at = laterTime(at, previous.FinishedAt)
	}
	session := NativeSession{NativeTarget: target, AttemptID: newID(), State: NativeLaunchIntended, IntendedAt: at}
	err = l.publishNativeSession(records.conditions, session)
	if err != nil {
		return NativeLaunch{}, err
	}
	return NativeLaunch{session}, nil
}

// FinishNativeSession consumes evidence available only to the live launch
// owner. A stale grant cannot complete an already finished or newer attempt.
func (l *Local) FinishNativeSession(grant NativeLaunch, state NativeSessionState, code *int) (NativeSession, error) {
	session := grant.session
	if !session.Valid() || !validNativeExit(state, code) {
		return NativeSession{}, ErrInvalid
	}
	var records eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		records.view = view
		current, err := readNativeSession(&records, session.ProjectID, session.TaskID)
		if err != nil {
			return err
		}
		if current == nil || current.AttemptID != session.AttemptID || current.NativeTarget != session.NativeTarget ||
			current.State != NativeLaunchIntended {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return NativeSession{}, err
	}
	at, err := l.executionMutationTime(session.IntendedAt)
	if err != nil {
		return NativeSession{}, err
	}
	session.State, session.FinishedAt, session.ExitCode = state, at, code
	if err := l.publishNativeSession(records.conditions, session); err != nil {
		return NativeSession{}, err
	}
	return session, nil
}

func readNativeSession(db recordGetter, owner project.ID, task TaskID) (*NativeSession, error) {
	s, err := readNativeSessionRow(db, reservationActiveKey(owner, task))
	if err != nil || s == nil || !s.Held() {
		return s, err
	}
	held, err := readNativeLease(db, s.key())
	if err != nil || held == nil || held.AttemptID != s.AttemptID {
		return nil, store.ErrCorrupt
	}
	return s, nil
}

func readNativeSessionRow(db recordGetter, key string) (*NativeSession, error) {
	raw, err := db.Get(nativeAudit, key)
	if err != nil || raw == nil {
		return nil, err
	}
	return decodeNativeSessionRow(key, raw)
}

func decodeNativeSessionRow(key string, raw []byte) (*NativeSession, error) {
	var row NativeSession
	if json.Unmarshal(raw, &row, json.RejectUnknownMembers(true)) != nil || !row.Valid() ||
		reservationActiveKey(row.ProjectID, row.TaskID) != key {
		return nil, store.ErrCorrupt
	}
	return &row, nil
}

func readNativeLease(db recordGetter, key string) (*NativeSession, error) {
	raw, err := db.Get(nativeLeases, key)
	if err != nil || raw == nil {
		return nil, err
	}
	taskKey, attempt, found := strings.Cut(string(raw), ":")
	if !found {
		return nil, store.ErrCorrupt
	}
	s, err := readNativeSessionRow(db, taskKey)
	if err != nil || s == nil || !s.Held() || s.key() != key || s.AttemptID != attempt {
		return nil, store.ErrCorrupt
	}
	target, _, err := selectableNativeTarget(db, s.ProjectID, s.TaskID, s.RunID)
	if err != nil || target != s.NativeTarget {
		return nil, store.ErrCorrupt
	}
	return s, nil
}

// A missing index entry is only a fast negative lookup. The same snapshot
// must also rule out an outstanding task record before granting ownership.
// The observed empty index entry fences concurrent grants at commit.
func checkNativeLeaseAbsent(db recordScanner, key string) error {
	var after string
	for {
		rows, err := db.Scan(nativeAudit, after, MaxPageSize)
		if err != nil {
			return err
		}
		for _, record := range rows {
			row, err := decodeNativeSessionRow(record.Key, record.Value)
			if err != nil || (row.Held() && row.key() == key) {
				return store.ErrCorrupt
			}
		}
		if len(rows) < MaxPageSize {
			return nil
		}
		after = rows[len(rows)-1].Key
	}
}

func (l *Local) publishNativeSession(conditions []store.Condition, s NativeSession) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	taskKey := reservationActiveKey(s.ProjectID, s.TaskID)
	lease := store.Change{Namespace: nativeLeases, Key: s.key(), Delete: !s.Held()}
	if s.Held() {
		lease.Value = []byte(taskKey + ":" + s.AttemptID)
	}
	err = l.db.WriteIf(conditions, []store.Change{{Namespace: nativeAudit, Key: taskKey, Value: raw}, lease},
		[]store.NewEvent{{Namespace: nativeAudit, Data: raw}})
	if errors.Is(err, store.ErrConflict) {
		return ErrConflict
	}
	return err
}

func requireNativeResourceRemoval(db recordGetter, run Run, execution HarnessExecution) error {
	current, err := readNativeSession(db, run.ProjectID, run.TaskID)
	if err != nil {
		return err
	}
	if current != nil && current.Held() && current.RunID == run.ID {
		return ErrNativeBusy
	}
	if execution.Completion.Result != nil && harness.IsNativeAdapter(run.HarnessAdapter) {
		id := harness.NativeSessionID(execution.Completion.Result.Continuation.SessionID)
		if id != "" {
			held, err := readNativeLease(db, run.HarnessAdapter+"/"+id)
			if err != nil || held != nil && held.RunID == run.ID {
				return store.ErrCorrupt
			}
		}
	}
	return nil
}
