package tracking

import (
	"context"
	"errors"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// dispatchSessionRun points from a card to the record of the last session
// that reopened one of its autopilot runs. While that record is open the
// session holds the card: no run of it is admitted and the reopened run's
// workspace is not removed. A record that ended holds nothing, so the entry
// needs no removal.
const dispatchSessionRun = "tracking.dispatch_sessions_run"

// ErrRunBusy is a run that cannot be reopened now: the card has a launched
// run, or a session that reopened one of its runs has not ended.
var ErrRunBusy = errors.New("the card has a running agent or an open run session")

// FindRunConversation resolves the conversation and the checkout of an ended
// autopilot run of a task at the revision the person reviewed.
func (l *Local) FindRunConversation(owner project.ID, task TaskID, run RunID, revision uint64) (RunConversation, error) {
	if !run.Valid() || revision == 0 {
		return RunConversation{}, ErrInvalid
	}
	var found RunConversation
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		found, err = reviewedConversation(view, owner, task, run, revision)
		return err
	})
	return found, err
}

// reviewedConversation is runContinuation for a card at the reviewed
// revision that no launched run occupies. A prepared claim may exist: its
// launch reads the open session and is refused.
func reviewedConversation(db recordGetter, owner project.ID, task TaskID, run RunID, revision uint64) (RunConversation, error) {
	current, _, err := readTask(db, owner, task)
	if err != nil {
		return RunConversation{}, err
	}
	if current.Revision != revision {
		return RunConversation{}, ErrConflict
	}
	active, err := readActiveReservation(db, owner, task)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return RunConversation{}, err
	}
	if active.claim.ID != "" {
		launched, _, err := readRunForBinding(db, owner, active.claim.ID)
		if err != nil {
			return RunConversation{}, err
		}
		if launched.State == RunLaunchIntended || active.claim.TAD {
			return RunConversation{}, ErrRunBusy
		}
	}
	found, _, err := runContinuation(db, owner, task, run)
	found.Phase = current.Phase
	return found, err
}

// RecordRunSession records the session that reopens the conversation of the
// ended run s names, before the session starts, so nothing removes the run's
// workspace or admits its card in between. The harness, the conversation and
// the phase come from the daemon's records, read again in the transaction
// that commits the hold.
func (l *Local) RecordRunSession(ctx context.Context, s DispatchSession, revision uint64) (DispatchSession, error) {
	return l.recordSession(ctx, s, func(db store.RecordView, s *DispatchSession) ([]store.Change, error) {
		found, err := reviewedConversation(db, s.ProjectID, s.TaskID, s.Run, revision)
		if err != nil {
			return nil, err
		}
		held, err := openRunSession(db, s.ProjectID, s.TaskID)
		if err != nil {
			return nil, err
		}
		if held != nil {
			return nil, ErrRunBusy
		}
		s.Kind, s.Harness, s.Conversation, s.Phase = DispatchKindResume, found.Harness, found.ID, found.Phase
		if !s.Valid() {
			return nil, ErrInvalid
		}
		if err := requireFreeConversation(db, *s, false); err != nil {
			return nil, err
		}
		return []store.Change{{Namespace: dispatchSessionRun, Key: reservationActiveKey(s.ProjectID, s.TaskID), Value: []byte(s.key())}}, nil
	})
}

// requireFreeConversation refuses a second session of a conversation when
// one of the two reopens a run. runs limits the refusal to an open session
// that does, for a session that does not.
func requireFreeConversation(db store.RecordView, s DispatchSession, runs bool) error {
	open, err := openDispatchSessions(db)
	if err != nil {
		return err
	}
	for _, record := range open {
		if record.Harness == s.Harness && record.Conversation == s.Conversation && (record.Run != "" || !runs) {
			return ErrRunBusy
		}
	}
	return nil
}

// ConfirmRunSession records the tmux server that runs the session of an open
// run record, which was committed before the session started.
func (l *Local) ConfirmRunSession(ctx context.Context, session string, server int) (DispatchSession, error) {
	var record DispatchSession
	err := l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		var err error
		if record, err = openDispatchSession(db, session); err != nil {
			return nil, nil, err
		}
		if record.ServerPID = server; !record.Valid() {
			return nil, nil, ErrInvalid
		}
		change, event := dispatchSessionWrite(record, "confirmed")
		return []store.Change{change}, []store.NewEvent{event}, nil
	})
	if err != nil {
		return DispatchSession{}, err
	}
	return record, nil
}

// openRunSession is the open record of the session that reopened a run of
// the card, or nil. Its point reads fence the admission of a run and the
// removal of a workspace against a session that opens or ends meanwhile.
func openRunSession(db recordGetter, owner project.ID, task TaskID) (*DispatchSession, error) {
	key, err := db.Get(dispatchSessionRun, reservationActiveKey(owner, task))
	if err != nil || key == nil {
		return nil, err
	}
	record, _, err := read(db, dispatchSessionNamespace(owner), string(key), decodeDispatchSession)
	if err != nil || record.TaskID != task {
		return nil, store.ErrCorrupt
	}
	if record.End != "" {
		return nil, nil
	}
	return &record, nil
}

// requireNoRunSession keeps the workspace of a run while a session that
// reopened the run is open.
func requireNoRunSession(db recordGetter, run Run) error {
	held, err := openRunSession(db, run.ProjectID, run.TaskID)
	if err != nil {
		return err
	}
	if held != nil && held.Run == run.ID {
		return ErrRunBusy
	}
	return nil
}
