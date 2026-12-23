package tracking

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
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

// NativeCandidateDetails describes the recorded launch of a candidate.
type NativeCandidateDetails struct {
	Adapter   string    `json:"adapter,omitempty"`
	Phase     Phase     `json:"phase,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	// Task 67 members, optional so older daemons stay readable. Outcome is
	// empty when unknown. Attempt counts this run within its retry series,
	// from 1, out of Limit runs. Manual marks an operator-triggered run.
	// Reason is bounded, single-line display text.
	Outcome RunOutcome     `json:"outcome,omitempty"`
	Manual  bool           `json:"manual,omitempty"`
	Attempt int            `json:"attempt,omitempty"`
	Limit   int            `json:"limit,omitempty"`
	Reason  string         `json:"reason,omitempty"`
	State   DaemonRunState `json:"state,omitempty"`
}

// RunOutcome is how a finished daemon run ended.
type RunOutcome string

const (
	// RunReported ended with a terminal card report.
	RunReported RunOutcome = "reported"
	// RunFailed exited without a terminal card report.
	RunFailed RunOutcome = "failed"
	// RunTimedOut reached its confirmed timeout.
	RunTimedOut RunOutcome = "timed_out"
)

// DaemonRunState describes a display-only managed harness attempt.
type DaemonRunState string

const (
	DaemonRunRunning     DaemonRunState = "running"
	DaemonRunUncertain   DaemonRunState = "process_uncertain"
	DaemonRunUnavailable DaemonRunState = "continuation_unavailable"
)

func (s DaemonRunState) Label() string {
	switch s {
	case DaemonRunRunning:
		return "running"
	case DaemonRunUncertain:
		return "process status uncertain"
	case DaemonRunUnavailable:
		return "continuation unavailable"
	}
	return ""
}

// MaxRunReason bounds NativeCandidateDetails.Reason in bytes.
const MaxRunReason = 160

func (d NativeCandidateDetails) validOutcome() bool {
	if d.Outcome != "" && (d.State == DaemonRunRunning || d.State == DaemonRunUncertain) {
		return false
	}
	switch d.Outcome {
	case "", RunReported, RunFailed, RunTimedOut:
	default:
		return false
	}
	return d.Attempt >= 0 && d.Limit >= 0 && d.Attempt <= d.Limit && d.Limit <= 11 && (d.Attempt == 0) == (d.Limit == 0) &&
		len(d.Reason) <= MaxRunReason && utf8.ValidString(d.Reason) && !strings.ContainsFunc(d.Reason, unicode.IsControl)
}

type NativeStatus struct {
	ProjectID        project.ID                       `json:"project_id"`
	TaskID           TaskID                           `json:"task_id"`
	Candidates       []RunID                          `json:"candidate_runs"`
	CandidateDetails map[RunID]NativeCandidateDetails `json:"candidate_details,omitempty"`
	MoreCandidates   bool                             `json:"more_candidates,omitempty"`
	// Released lists finished runs whose workspace is no longer ready. They
	// are recorded history with details, never selectable for a handoff.
	Released     []RunID `json:"released_runs,omitempty"`
	MoreReleased bool    `json:"more_released,omitempty"`
	// History lists live attempts and records without a resumable session.
	History     []RunID        `json:"historical_runs,omitempty"`
	MoreHistory bool           `json:"more_history,omitempty"`
	Last        *NativeSession `json:"last_attempt,omitempty"`
}

// RunsByStart orders all listed runs together for display,
// newest first, without changing the sorted-ID wire reply.
func (s NativeStatus) RunsByStart() []RunID {
	ids := slices.Concat(s.Candidates, s.Released, s.History)
	slices.SortFunc(ids, s.compareStart)
	return ids
}

func (s NativeStatus) compareStart(a, b RunID) int {
	return cmp.Or(s.CandidateDetails[b].StartedAt.Compare(s.CandidateDetails[a].StartedAt), cmp.Compare(a, b))
}

func (s NativeStatus) Valid() bool {
	if !s.ProjectID.Valid() || !s.TaskID.Valid() || s.Candidates == nil ||
		!validNativeRuns(s.Candidates, s.MoreCandidates) || !validNativeRuns(s.Released, s.MoreReleased) ||
		!validNativeRuns(s.History, s.MoreHistory) {
		return false
	}
	for _, id := range s.Released {
		if _, selectable := slices.BinarySearch(s.Candidates, id); selectable {
			return false
		}
	}
	for _, id := range s.History {
		_, selectable := slices.BinarySearch(s.Candidates, id)
		_, released := slices.BinarySearch(s.Released, id)
		if selectable || released || s.CandidateDetails[id].State.Label() == "" {
			return false
		}
	}
	for id, details := range s.CandidateDetails {
		_, selectable := slices.BinarySearch(s.Candidates, id)
		_, released := slices.BinarySearch(s.Released, id)
		_, history := slices.BinarySearch(s.History, id)
		if !selectable && !released && !history || !history && details.State != "" ||
			details.Adapter != "" && !harness.IsNativeAdapter(details.Adapter) ||
			details.Phase != "" && !flow.ValidName(string(details.Phase)) ||
			!details.StartedAt.IsZero() && !validInboxTime(details.StartedAt) || !details.validOutcome() {
			return false
		}
	}
	return s.Last == nil || s.Last.Valid() && s.Last.ProjectID == s.ProjectID && s.Last.TaskID == s.TaskID
}

// validNativeRuns accepts a bounded window of distinct run IDs in sorted
// order. Only a full window can say that more runs exist.
func validNativeRuns(ids []RunID, more bool) bool {
	if len(ids) > MaxNativeCandidates || more && len(ids) != MaxNativeCandidates || !slices.IsSorted(ids) {
		return false
	}
	for i, id := range ids {
		if !id.Valid() || i > 0 && id == ids[i-1] {
			return false
		}
	}
	return true
}

// keepNewest adds a run to a bounded window, dropping the oldest run and
// its details when the window overflows.
func (s *NativeStatus) keepNewest(ids []RunID, id RunID) ([]RunID, bool) {
	ids = append(ids, id)
	if len(ids) <= MaxNativeCandidates {
		return ids, false
	}
	oldest := slices.MaxFunc(ids, s.compareStart)
	delete(s.CandidateDetails, oldest)
	return slices.DeleteFunc(ids, func(id RunID) bool { return id == oldest }), true
}

func (l *Local) GetNativeStatus(owner project.ID, id TaskID) (NativeStatus, error) {
	status := NativeStatus{
		ProjectID: owner, TaskID: id, Candidates: []RunID{}, CandidateDetails: make(map[RunID]NativeCandidateDetails),
	}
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
			_, _, metadata, err := nativeTarget(view, owner, id, run)
			details := metadata.NativeCandidateDetails
			released := errors.Is(err, ErrNativeWorkspace) && details.State == ""
			if !released && details.State == "" && err != nil {
				if skippableNativeTarget(err) {
					return false, nil
				}
				return false, err
			}
			if details.Outcome != "" || details.State == DaemonRunRunning {
				marker, _, err := read(view, cardRunNamespace(owner, id), string(run), decodeCardRun)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return false, err
				}
				if details.State == DaemonRunRunning && marker.Finished {
					// Startup recovery finalized the card marker but
					// has no proof of a stopped harness process.
					details.State = DaemonRunUncertain
				}
				if details.Outcome != "" && (marker.TerminalReport || marker.ReportedFailure) {
					details.Outcome, details.Reason = RunReported, ""
				}
			}
			status.CandidateDetails[run] = details
			var more bool
			switch {
			case details.State != "":
				status.History, more = status.keepNewest(status.History, run)
				status.MoreHistory = status.MoreHistory || more
			case released:
				status.Released, more = status.keepNewest(status.Released, run)
				status.MoreReleased = status.MoreReleased || more
			default:
				status.Candidates, more = status.keepNewest(status.Candidates, run)
				status.MoreCandidates = status.MoreCandidates || more
			}
			return false, nil
		})
	})
	slices.Sort(status.Candidates)
	slices.Sort(status.Released)
	slices.Sort(status.History)
	return status, err
}

// SupersededAutopilotWorkspaces checks whether the completed run should retain
// its isolated checkout, and identifies strictly older eligible runs to retire
// through the normal removal guards. Card revisions order runs even when the
// launch times tie. This reads all attempts independently of the status windows.
func (l *Local) SupersededAutopilotWorkspaces(owner project.ID, task TaskID, id RunID) (older []RunID, keep bool, err error) {
	err = l.db.ReadRecords(func(view store.RecordView) error {
		older, keep, err = supersededAutopilotWorkspaces(view, owner, task, id)
		return err
	})
	return older, keep, err
}

func supersededAutopilotWorkspaces(view store.RecordView, owner project.ID, task TaskID, id RunID) (older []RunID, keep bool, err error) {
	if _, _, err := readTask(view, owner, task); err != nil {
		return nil, false, err
	}
	_, _, current, err := nativeTarget(view, owner, task, id)
	if skippableNativeTarget(err) {
		return nil, false, nil
	}
	if err != nil || current.taskRevision == 0 {
		return nil, false, err
	}
	keep = true
	err = eachNativeAttempt(view, owner, task, func(row HarnessExecution) (bool, error) {
		_, _, candidate, err := nativeTarget(view, owner, task, row.RunID)
		if skippableNativeTarget(err) {
			return false, nil
		}
		if err != nil || candidate.taskRevision == 0 {
			return false, err
		}
		if candidate.taskRevision > current.taskRevision {
			keep = false
			return true, nil
		}
		if candidate.taskRevision < current.taskRevision {
			older = append(older, row.RunID)
		}
		return false, nil
	})
	return older, keep, err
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
		activeRun, _, err := readRunForBinding(records, owner, active.claim.ID)
		if err != nil {
			return nativeSelection{}, err
		}
		if activeRun.State == RunLaunchIntended || active.claim.TAD {
			return nativeSelection{}, ErrNativeBusy
		}
	}
	selected := nativeSelection{last: last}
	if run != "" {
		selected.target, selected.bundle, _, err = nativeTarget(records, owner, task, run)
		return selected, err
	}
	unavailable := ErrNativeMissing
	err = eachNativeAttempt(records.view, owner, task, func(row HarnessExecution) (bool, error) {
		candidate, workspace, _, err := nativeTarget(records, owner, task, row.RunID)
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

type nativeRunDetails struct {
	NativeCandidateDetails
	taskRevision uint64
}

func nativeTarget(db recordGetter, owner project.ID, task TaskID, id RunID) (NativeTarget, RunResources, nativeRunDetails, error) {
	run, binding, err := readRun(db, owner, id)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && (run.TaskID != task || run.HarnessAdapter == "" || run.TAD):
		return NativeTarget{}, RunResources{}, nativeRunDetails{}, ErrNativeMissing
	case err != nil:
		return NativeTarget{}, RunResources{}, nativeRunDetails{}, err
	}
	var bundle RunResources
	row, err := readHarnessExecutionWithResources(db, run, binding.claim, &bundle)
	if err != nil {
		return NativeTarget{}, RunResources{}, nativeRunDetails{}, err
	}
	if !harness.IsNativeAdapter(row.Adapter) {
		return NativeTarget{}, RunResources{}, nativeRunDetails{}, ErrNativeUnsupported
	}
	details := nativeRunDetails{NativeCandidateDetails: NativeCandidateDetails{
		Adapter: row.Adapter, Phase: run.Phase, StartedAt: row.IntendedAt, Manual: run.Manual,
	}}
	if a := binding.claim.Autopilot; a.Attempt > 0 {
		details.Attempt, details.Limit = a.Attempt, a.Retry.Retries+1
	}
	if !row.CapacityReleased {
		if run.Skill != "" {
			details.State = DaemonRunUncertain
			if row.Completion == nil && binding.claim.Revision == 1 && (!run.Interactive || row.InteractiveStarted) {
				details.State = DaemonRunRunning
			}
		}
		return NativeTarget{}, RunResources{}, details, ErrNativeMissing
	}
	if run.Skill != "" {
		details.taskRevision = run.TaskRevision
		details.Outcome, details.Reason = processOutcome(*row.Completion)
		details.State = DaemonRunUnavailable
	}
	if row.Completion.Result == nil || row.Completion.Result.Continuation.SessionID == "" {
		return NativeTarget{}, RunResources{}, details, ErrNativeMissing
	}
	continuation := row.Completion.Result.Continuation
	normalized := harness.NativeSessionID(continuation.SessionID)
	if normalized == "" || continuation.Context != "" {
		return NativeTarget{}, RunResources{}, details, ErrNativeInvalid
	}
	if bundle.State != ResourcesReady {
		details.State = ""
		return NativeTarget{}, RunResources{}, details, ErrNativeWorkspace
	}
	if bundle.Main != "" || row.Completion.NativeWorkspaceUnavailable {
		// Native ownership requires the reverified, original isolated worktree.
		return NativeTarget{}, RunResources{}, details, ErrNativeWorkspace
	}
	details.State = ""
	return NativeTarget{owner, task, id, row.Adapter, normalized, row.ResourceRevision}, bundle, details, nil
}

// processOutcome describes how a flow skill run's process ended, before any
// terminal card report is considered. Reasons are fixed single-line text.
func processOutcome(c HarnessCompletion) (RunOutcome, string) {
	switch {
	case c.Outcome == HarnessTimedOut:
		return RunTimedOut, "harness timed out"
	case c.Outcome == HarnessCanceled:
		return RunFailed, "run was canceled"
	case c.Outcome == HarnessStartFailed:
		return RunFailed, "harness could not start"
	case *c.ExitCode == -1:
		return RunFailed, "terminated by a signal without a task report"
	case *c.ExitCode != 0:
		return RunFailed, fmt.Sprintf("exited with code %d without a task report", *c.ExitCode)
	default:
		return RunFailed, "exited without a task report"
	}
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
	target, _, _, err := nativeTarget(db, s.ProjectID, s.TaskID, s.RunID)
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
