package tracking

import (
	"cmp"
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

// MaxTaskRuns bounds each list of runs in one TaskRuns reply.
const MaxTaskRuns = 32

var (
	// ErrRunMissing is a run without a conversation that can be reopened.
	ErrRunMissing = errors.New("run has no conversation to reopen")
	// ErrRunWorkspace is a run whose own ready checkout is gone.
	ErrRunWorkspace = errors.New("run conversation requires its original ready worktree")
)

// RunDetails describes the recorded launch and end of a listed run.
type RunDetails struct {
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

// MaxRunReason bounds RunDetails.Reason in bytes.
const MaxRunReason = 160

func (d RunDetails) validOutcome() bool {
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

// TaskRuns lists a task's daemon runs for display and for the choice of one
// to reopen.
type TaskRuns struct {
	ProjectID        project.ID           `json:"project_id"`
	TaskID           TaskID               `json:"task_id"`
	Candidates       []RunID              `json:"candidate_runs"`
	CandidateDetails map[RunID]RunDetails `json:"candidate_details,omitempty"`
	MoreCandidates   bool                 `json:"more_candidates,omitempty"`
	// Released lists finished runs whose workspace is no longer ready. They
	// are recorded history with details and cannot be reopened.
	Released     []RunID `json:"released_runs,omitempty"`
	MoreReleased bool    `json:"more_released,omitempty"`
	// History lists live attempts and records without a resumable session.
	History     []RunID `json:"historical_runs,omitempty"`
	MoreHistory bool    `json:"more_history,omitempty"`
	// Lost is the open record of a session that reopened a run of the task,
	// when tmux does not list the session and the daemon cannot prove that
	// it ended. It holds the card until a person ends it. The daemon adds it.
	Lost *DispatchSession `json:"lost_session,omitempty"`
}

// RunsByStart orders all listed runs together for display,
// newest first, without changing the sorted-ID wire reply.
func (s TaskRuns) RunsByStart() []RunID {
	ids := slices.Concat(s.Candidates, s.Released, s.History)
	slices.SortFunc(ids, s.compareStart)
	return ids
}

func (s TaskRuns) compareStart(a, b RunID) int {
	return cmp.Or(s.CandidateDetails[b].StartedAt.Compare(s.CandidateDetails[a].StartedAt), cmp.Compare(a, b))
}

func (s TaskRuns) Valid() bool {
	if !s.ProjectID.Valid() || !s.TaskID.Valid() || s.Candidates == nil ||
		!validTaskRuns(s.Candidates, s.MoreCandidates) || !validTaskRuns(s.Released, s.MoreReleased) ||
		!validTaskRuns(s.History, s.MoreHistory) ||
		s.Lost != nil && (!s.Lost.Valid() || s.Lost.End != "" || s.Lost.Run == "" || s.Lost.ProjectID != s.ProjectID || s.Lost.TaskID != s.TaskID) {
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
	return true
}

// validTaskRuns accepts a bounded window of distinct run IDs in sorted
// order. Only a full window can say that more runs exist.
func validTaskRuns(ids []RunID, more bool) bool {
	if len(ids) > MaxTaskRuns || more && len(ids) != MaxTaskRuns || !slices.IsSorted(ids) {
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
func (s *TaskRuns) keepNewest(ids []RunID, id RunID) ([]RunID, bool) {
	ids = append(ids, id)
	if len(ids) <= MaxTaskRuns {
		return ids, false
	}
	oldest := slices.MaxFunc(ids, s.compareStart)
	delete(s.CandidateDetails, oldest)
	return slices.DeleteFunc(ids, func(id RunID) bool { return id == oldest }), true
}

func (l *Local) GetTaskRuns(owner project.ID, id TaskID) (TaskRuns, error) {
	status := TaskRuns{
		ProjectID: owner, TaskID: id, Candidates: []RunID{}, CandidateDetails: make(map[RunID]RunDetails),
	}
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readTask(view, owner, id); err != nil {
			return err
		}
		return eachTaskRun(view, owner, id, func(row HarnessExecution) (bool, error) {
			run := row.RunID
			_, metadata, err := runContinuation(view, owner, id, run)
			details := metadata.RunDetails
			released := errors.Is(err, ErrRunWorkspace) && details.State == ""
			if !released && details.State == "" && err != nil {
				if noContinuation(err) {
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
		if _, _, err := readTask(view, owner, task); err != nil {
			return err
		}
		_, current, err := runContinuation(view, owner, task, id)
		if noContinuation(err) {
			return nil
		}
		if err != nil || current.taskRevision == 0 {
			return err
		}
		keep = true
		return eachTaskRun(view, owner, task, func(row HarnessExecution) (bool, error) {
			_, candidate, err := runContinuation(view, owner, task, row.RunID)
			if noContinuation(err) {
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
	})
	return older, keep, err
}

func noContinuation(err error) bool {
	return errors.Is(err, ErrRunMissing) || errors.Is(err, ErrRunWorkspace)
}

func eachTaskRun(view store.RecordView, owner project.ID, task TaskID, visit func(HarnessExecution) (bool, error)) error {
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

type runEvidence struct {
	RunDetails
	taskRevision uint64
}

// RunConversation is the conversation of an ended autopilot run, as the
// daemon's own records have it, and the checkout the run worked in.
type RunConversation struct {
	Harness string
	ID      string
	// Phase is the card's phase, whose launch settings a session gets.
	Phase     Phase
	Workspace RunResources
}

// runContinuation reads the conversation of a task's run once its process
// has ended with proof and its isolated checkout is still ready.
func runContinuation(db recordGetter, owner project.ID, task TaskID, id RunID) (RunConversation, runEvidence, error) {
	run, binding, err := readRun(db, owner, id)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && (run.TaskID != task || run.HarnessAdapter == "" || run.TAD):
		return RunConversation{}, runEvidence{}, ErrRunMissing
	case err != nil:
		return RunConversation{}, runEvidence{}, err
	}
	var bundle RunResources
	row, err := readHarnessExecutionWithResources(db, run, binding.claim, &bundle)
	if err != nil {
		return RunConversation{}, runEvidence{}, err
	}
	if !harness.IsNativeAdapter(row.Adapter) {
		return RunConversation{}, runEvidence{}, ErrRunMissing
	}
	details := runEvidence{RunDetails: RunDetails{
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
		return RunConversation{}, details, ErrRunMissing
	}
	if run.Skill != "" {
		details.taskRevision = run.TaskRevision
		details.Outcome, details.Reason = processOutcome(*row.Completion)
		details.State = DaemonRunUnavailable
	}
	if row.Completion.Result == nil {
		return RunConversation{}, details, ErrRunMissing
	}
	continuation := row.Completion.Result.Continuation
	conversation := harness.NativeSessionID(continuation.SessionID)
	if conversation == "" || continuation.Context != "" {
		return RunConversation{}, details, ErrRunMissing
	}
	if bundle.State != ResourcesReady {
		details.State = ""
		return RunConversation{}, details, ErrRunWorkspace
	}
	if bundle.Main != "" || row.Completion.NativeWorkspaceUnavailable {
		// Only the reverified, original isolated worktree can be reopened.
		return RunConversation{}, details, ErrRunWorkspace
	}
	details.State = ""
	return RunConversation{Harness: row.Adapter, ID: conversation, Workspace: bundle}, details, nil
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
