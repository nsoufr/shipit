package tracking

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	// DispatchKindDispatch is a fresh harness session for a task.
	DispatchKindDispatch = "dispatch"
	// DispatchKindResume reopens one of the task's conversations.
	DispatchKindResume = "resume"

	// DispatchEndOverview is a session ended through the daemon from the
	// overview.
	DispatchEndOverview = "overview"
	// DispatchEndExited is a session that was gone while the daemon that
	// recorded the end was watching it: its harness exited.
	DispatchEndExited = "exited"
	// DispatchEndUnobserved is a session that ended while no daemon
	// watched it, so its record has only the time the end was noticed.
	DispatchEndUnobserved = "unobserved"

	// MaxDispatchSessions bounds one listing of a task's records.
	MaxDispatchSessions = 100

	// dispatchSessionEvents is the audit namespace of the records. Metrics
	// and the workflow read only the tracking audit namespace, so a record
	// never counts as workflow activity; its project_id wakes only that
	// project's overviews.
	dispatchSessionEvents = "tracking.dispatch_sessions"
	// dispatchSessionOpen indexes the records without an end by their tmux
	// session name, which tmux gives to one live session at a time.
	dispatchSessionOpen = "tracking.dispatch_sessions_open"
	dispatchSessionPage = 64
	maxDispatchDir      = 4096
)

var (
	dispatchSessionName = regexp.MustCompile(`^shipit-[a-z0-9][a-z0-9_-]{0,56}$`)
	dispatchSkillName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	dispatchUUID        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dispatchEnds        = []string{DispatchEndOverview, DispatchEndExited, DispatchEndUnobserved}
)

// ValidDispatchSessionName reports a name Shipit gives a session on its
// tmux server. It holds nothing tmux reads as a target or a format.
func ValidDispatchSessionName(name string) bool { return dispatchSessionName.MatchString(name) }

// ValidDispatchSkill reports a phase skill name that is safe as a session
// label and cannot be read as an option.
func ValidDispatchSkill(name string) bool { return dispatchSkillName.MatchString(name) }

// ValidDispatchDir reports a directory a session can be recorded in: an
// absolute path of bounded length without control characters.
func ValidDispatchDir(dir string) bool {
	return filepath.IsAbs(dir) && len(dir) <= maxDispatchDir && !strings.ContainsFunc(dir, unicode.IsControl)
}

func dispatchSessionNamespace(owner project.ID) string {
	return dispatchSessionEvents + "." + string(owner)
}

// DispatchSession is the daemon's record of one session it started for a
// dispatch or a resume from the overview. It is not part of the task, its
// revision or its workflow state, it is not a daemon run, and it grants or
// records no decision. The record of a session that reopened a run holds
// that run's workspace and its card while it is open (see run_session.go).
type DispatchSession struct {
	// ID is the start time in nanoseconds and the session name.
	ID string `json:"id"`
	// Session is the name of the session on Shipit's tmux server.
	Session   string     `json:"session"`
	ProjectID project.ID `json:"project_id"`
	TaskID    TaskID     `json:"task_id"`
	Harness   string     `json:"harness"`
	Kind      string     `json:"kind"`
	// Phase is the phase the dispatch or resume was reviewed in.
	Phase Phase `json:"phase"`
	// Skill is the phase skill of a dispatch; a custom prompt has none.
	Skill string `json:"skill,omitempty"`
	// Conversation is the harness conversation's UUID when the daemon
	// knows it: a resume reopens it, and a Claude dispatch can name it.
	Conversation string `json:"conversation,omitempty"`
	// DispatchToken links a fresh dispatch to its first transcript message.
	DispatchToken string `json:"dispatch_token,omitempty"`
	// Run is the ended autopilot run whose conversation a resume reopens in
	// the run's own checkout. While the record is open it holds the run's
	// workspace and its card.
	Run RunID  `json:"run,omitempty"`
	Dir string `json:"dir"`
	// ServerPID is the process ID of the tmux server the session was
	// started on, when the daemon learned it. That the process is gone is
	// evidence that the session ended. The record of a reopened run is
	// written before its session starts and has none until tmux shows it.
	ServerPID int       `json:"server_pid,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// EndedAt is when the daemon ended the session or noticed it gone.
	EndedAt time.Time `json:"ended_at,omitzero"`
	// End is how the session ended, once the daemon observed it.
	End string `json:"end,omitempty"`
}

// DispatchSessionList is a task's records, newest first. More says that
// older records exist beyond MaxDispatchSessions.
type DispatchSessionList struct {
	Sessions []DispatchSession `json:"sessions"`
	More     bool              `json:"more"`
}

func dispatchSessionID(started time.Time, session string) string {
	return fmt.Sprintf("%016x-%s", started.UnixNano(), session)
}

func (s DispatchSession) key() string { return string(s.TaskID) + "/" + s.ID }

// Valid reports a complete record: open, or ended in one of the known ways.
func (s DispatchSession) Valid() bool {
	if !ValidDispatchSessionName(s.Session) || s.StartedAt.IsZero() || s.ID != dispatchSessionID(s.StartedAt, s.Session) ||
		!s.ProjectID.Valid() || !s.TaskID.Valid() || s.Harness != "claude" && s.Harness != "codex" ||
		!flow.ValidName(string(s.Phase)) || !ValidDispatchDir(s.Dir) || s.ServerPID < 0 ||
		(s.End == "") != s.EndedAt.IsZero() || s.End != "" && !slices.Contains(dispatchEnds, s.End) {
		return false
	}
	conversation := s.Conversation == "" || dispatchUUID.MatchString(s.Conversation)
	switch s.Kind {
	case DispatchKindDispatch:
		return conversation && dispatchUUID.MatchString(s.DispatchToken) && s.Run == "" && (s.Skill == "" || ValidDispatchSkill(s.Skill))
	case DispatchKindResume:
		return conversation && s.Conversation != "" && s.DispatchToken == "" && s.Skill == "" && (s.Run == "" || s.Run.Valid())
	}
	return false
}

// dispatchSessionRef is the open index's value: where the record is.
type dispatchSessionRef struct {
	ProjectID project.ID `json:"project_id"`
	Key       string     `json:"key"`
}

func decodeDispatchSession(namespace, key string, data []byte) (DispatchSession, error) {
	var record DispatchSession
	if json.Unmarshal(data, &record) != nil || !record.Valid() || record.key() != key ||
		dispatchSessionNamespace(record.ProjectID) != namespace {
		return DispatchSession{}, store.ErrCorrupt
	}
	return record, nil
}

// openDispatchSession reads the open record of a session name. An index
// entry without the open record of that session is corruption.
func openDispatchSession(db recordGetter, session string) (DispatchSession, error) {
	ref, _, err := read(db, dispatchSessionOpen, session, func(_, _ string, data []byte) (dispatchSessionRef, error) {
		var ref dispatchSessionRef
		if json.Unmarshal(data, &ref) != nil || !ref.ProjectID.Valid() || ref.Key == "" {
			return dispatchSessionRef{}, store.ErrCorrupt
		}
		return ref, nil
	})
	if err != nil {
		return DispatchSession{}, err
	}
	record, _, err := read(db, dispatchSessionNamespace(ref.ProjectID), ref.Key, decodeDispatchSession)
	if err != nil || record.End != "" || record.Session != session {
		return DispatchSession{}, store.ErrCorrupt
	}
	return record, nil
}

func dispatchSessionWrite(record DispatchSession, event string) (store.Change, store.NewEvent) {
	// The record and the event hold only strings and times, so they encode.
	value, _ := json.Marshal(record)
	at := record.StartedAt
	if record.End != "" {
		at = record.EndedAt
	}
	audit, _ := json.Marshal(struct {
		ProjectID project.ID `json:"project_id"`
		TaskID    TaskID     `json:"task_id"`
		ID        string     `json:"id"`
		Session   string     `json:"session"`
		Event     string     `json:"event"`
		End       string     `json:"end,omitempty"`
		At        time.Time  `json:"at"`
	}{record.ProjectID, record.TaskID, record.ID, record.Session, event, record.End, at})
	return store.Change{Namespace: dispatchSessionNamespace(record.ProjectID), Key: record.key(), Value: value},
		store.NewEvent{Namespace: dispatchSessionEvents, Data: audit}
}

// closeDispatchSession ends the open record of a session name.
func closeDispatchSession(db recordGetter, session, end string, at time.Time) (DispatchSession, []store.Change, []store.NewEvent, error) {
	record, err := openDispatchSession(db, session)
	if err != nil {
		return DispatchSession{}, nil, nil, err
	}
	record.End, record.EndedAt = end, at
	change, event := dispatchSessionWrite(record, "ended")
	return record, []store.Change{change, {Namespace: dispatchSessionOpen, Key: session, Delete: true}}, []store.NewEvent{event}, nil
}

// RecordDispatchSession records a session the daemon just started for an
// existing task. It sets the ID and the start time. A record still open
// under the same session name belongs to a session that ended unobserved,
// since tmux gives a name to one live session at a time, and is closed in
// the same transaction.
func (l *Local) RecordDispatchSession(ctx context.Context, s DispatchSession) (DispatchSession, error) {
	return l.recordSession(ctx, s, func(db store.RecordView, s *DispatchSession) ([]store.Change, error) {
		if !s.Valid() || s.Run != "" {
			return nil, ErrInvalid
		}
		if _, _, err := readTask(db, s.ProjectID, s.TaskID); err != nil || s.Kind != DispatchKindResume {
			return nil, err
		}
		return nil, requireFreeConversation(db, *s, true)
	})
}

// recordSession commits the open record of s with the changes resolve adds.
// resolve reads and completes the record in the same transaction.
func (l *Local) recordSession(ctx context.Context, s DispatchSession,
	resolve func(store.RecordView, *DispatchSession) ([]store.Change, error)) (DispatchSession, error) {
	if s.ID != "" || !s.StartedAt.IsZero() || !s.EndedAt.IsZero() || s.End != "" || !ValidDispatchSessionName(s.Session) {
		return DispatchSession{}, ErrInvalid
	}
	s.StartedAt = l.now().UTC()
	s.ID = dispatchSessionID(s.StartedAt, s.Session)
	err := l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		added, err := resolve(db, &s)
		if err != nil {
			return nil, nil, err
		}
		_, changes, events, err := closeDispatchSession(db, s.Session, DispatchEndUnobserved, s.StartedAt)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		namespace := dispatchSessionNamespace(s.ProjectID)
		if _, _, err := read(db, namespace, s.key(), decodeDispatchSession); !errors.Is(err, ErrNotFound) {
			return nil, nil, errors.Join(ErrConflict, err)
		}
		ref, _ := json.Marshal(dispatchSessionRef{ProjectID: s.ProjectID, Key: s.key()})
		change, event := dispatchSessionWrite(s, "started")
		changes = append(append(changes, added...), change, store.Change{Namespace: dispatchSessionOpen, Key: s.Session, Value: ref})
		return changes, append(events, event), nil
	})
	if err != nil {
		return DispatchSession{}, err
	}
	return s, nil
}

// EndDispatchSession closes the open record of a session name with how the
// daemon observed its end. Without an open record it reports ErrNotFound.
func (l *Local) EndDispatchSession(ctx context.Context, session, end string) (DispatchSession, error) {
	if !ValidDispatchSessionName(session) || !slices.Contains(dispatchEnds, end) {
		return DispatchSession{}, ErrInvalid
	}
	var record DispatchSession
	err := l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		closed, changes, events, err := closeDispatchSession(db, session, end, l.now().UTC())
		record = closed
		return changes, events, err
	})
	if err != nil {
		return DispatchSession{}, err
	}
	return record, nil
}

// OpenDispatchSessions lists every record without an end, by session name.
func (l *Local) OpenDispatchSessions() ([]DispatchSession, error) {
	var open []DispatchSession
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		open, err = openDispatchSessions(view)
		return err
	})
	return open, err
}

func openDispatchSessions(view store.RecordView) ([]DispatchSession, error) {
	var open []DispatchSession
	after := ""
	for {
		// The arguments are valid, so the scan cannot fail.
		rows, _ := view.Scan(dispatchSessionOpen, after, dispatchSessionPage)
		for _, row := range rows {
			record, err := openDispatchSession(view, row.Key)
			if err != nil {
				return nil, store.ErrCorrupt
			}
			open = append(open, record)
		}
		if len(rows) < dispatchSessionPage {
			return open, nil
		}
		after = rows[len(rows)-1].Key
	}
}

// DispatchSessions lists the records of an existing task, newest first.
func (l *Local) DispatchSessions(owner project.ID, task TaskID) (DispatchSessionList, error) {
	var records []DispatchSession
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readTask(view, owner, task); err != nil {
			return err
		}
		namespace, prefix := dispatchSessionNamespace(owner), string(task)+"/"
		after := prefix
		for {
			// The arguments are valid, so the scan cannot fail.
			rows, _ := view.Scan(namespace, after, dispatchSessionPage)
			for _, row := range rows {
				if !strings.HasPrefix(row.Key, prefix) {
					return nil
				}
				record, err := decodeDispatchSession(namespace, row.Key, row.Value)
				if err != nil {
					return err
				}
				records = append(records, record)
			}
			if len(rows) < dispatchSessionPage {
				return nil
			}
			after = rows[len(rows)-1].Key
		}
	})
	if err != nil {
		return DispatchSessionList{}, err
	}
	slices.Reverse(records)
	more := len(records) > MaxDispatchSessions
	return DispatchSessionList{Sessions: records[:min(len(records), MaxDispatchSessions)], More: more}, nil
}
