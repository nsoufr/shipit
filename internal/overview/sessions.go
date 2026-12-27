package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// Sessions lists and ends the background harness sessions that dispatches
// started. The host is the truth about which of them are running.
type Sessions interface {
	List(context.Context) ([]sessionhost.Session, error)
	Kill(context.Context, string) error
}

// SetSessions supplies the host of background sessions. Without one,
// dispatch runs in the foreground and note, when set, says why.
func (m *Model) SetSessions(s Sessions, note string) { m.sessions, m.sessionNote = s, note }

// Reattach is nonzero only after the person asked to return to a running
// session.
func (m *Model) Reattach() sessionhost.Session { return m.attach }

type sessionsListed struct {
	items []sessionhost.Session
	err   error
}

type sessionEnded struct {
	generation uint64
	session    sessionhost.Session
	err        error
}

// listSessions reads the running sessions on the refresh cadence. Listing
// costs no process while no session runs.
func (m *Model) listSessions() tea.Cmd {
	if m.sessions == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, time.Second)
		defer cancel()
		items, err := m.sessions.List(ctx)
		return sessionsListed{items, err}
	}
}

// acceptSessions keeps the last list that could be read.
func (m *Model) acceptSessions(msg sessionsListed) {
	if msg.err == nil {
		m.live = msg.items
		m.refreshLiveRunViews()
	}
}

func (m *Model) refreshLiveRunViews() {
	for i := range m.details {
		m.refreshLiveRuns(&m.details[i])
	}
}

func (m *Model) refreshLiveRuns(d *detailState) {
	old := d.selectedID()
	d.liveRuns = slices.DeleteFunc(m.taskSessions(d.owner, d.task), func(s sessionhost.Session) bool {
		return s.Labels.Run == ""
	})
	d.restoreSelection(old)
}

func (d *detailState) talkRunIDs(ids []tracking.RunID) []tracking.RunID {
	if len(d.liveRuns) == 0 {
		return ids
	}
	return slices.DeleteFunc(slices.Clone(ids), func(run tracking.RunID) bool {
		return slices.ContainsFunc(d.liveRuns, func(s sessionhost.Session) bool {
			return s.Labels.Run == string(run)
		})
	})
}

// taskSessions are the running sessions of one task, newest first.
func (m *Model) taskSessions(owner project.ID, task tracking.TaskID) []sessionhost.Session {
	var sessions []sessionhost.Session
	for _, s := range m.live {
		if s.Labels.Project == string(owner) && s.Labels.Task == string(task) {
			sessions = append(sessions, s)
		}
	}
	return sessions
}

func sessionHarness(s sessionhost.Session) string { return Harness(s.Labels.Harness).Name() }

// boardSession marks a card whose task has running sessions with the
// harness of the newest one, and how many run when there are several.
func (m *Model) boardSession(task tracking.TaskID) string {
	sessions := m.taskSessions(m.selection.owner, task)
	if len(sessions) == 0 {
		return ""
	}
	mark := "● " + sessionHarness(sessions[0])
	if len(sessions) > 1 {
		mark += fmt.Sprintf(" ×%d", len(sessions))
	}
	return mark
}

// sessionTarget is the running sessions of the task a task tab shows.
func (m *Model) sessionTarget(d *detailState) []sessionhost.Session {
	if d.task == "" || d.panel >= inbox {
		return nil
	}
	return m.taskSessions(d.owner, d.task)
}

// lostSessions is the session of a reopened run that holds the task while
// tmux does not list it and the daemon cannot prove its end, if any. It can
// only be ended.
func (m *Model) lostSessions(d *detailState) []sessionhost.Session {
	lost := d.data.runs.Lost
	if lost == nil || d.panel >= inbox || slices.ContainsFunc(m.live, func(s sessionhost.Session) bool { return s.ID == lost.Session }) {
		return nil
	}
	return []sessionhost.Session{{ID: lost.Session, Dir: lost.Dir, Started: lost.StartedAt, Labels: sessionhost.Labels{Project: string(lost.ProjectID),
		Task: string(lost.TaskID), Harness: lost.Harness, Kind: lost.Kind, Phase: string(lost.Phase), Conversation: lost.Conversation}}}
}

// returnKey returns to the only running session at once and otherwise lets
// the person choose, newest first.
func (m *Model) returnKey(d *detailState, sessions []sessionhost.Session) tea.Cmd {
	if len(sessions) == 1 {
		m.attach = sessions[0]
		return tea.Quit
	}
	c := &confirmation{}
	for _, s := range sessions {
		c.items = append(c.items, intent{label: "Return to " + sessionHarness(s) + " session started " + age(d.now(), s.Started), attach: s})
	}
	d.confirmation = c
	return nil
}

// endKey reviews ending a running or a lost session; with several, the
// person first chooses which.
func (m *Model) endKey(d *detailState, sessions, lost []sessionhost.Session) {
	c := &confirmation{chosen: len(sessions)+len(lost) == 1}
	for i, s := range slices.Concat(sessions, lost) {
		name := sessionHarness(s) + " session"
		if i >= len(sessions) {
			name = "lost " + name
		}
		c.items = append(c.items, intent{label: "End " + name + " started " + age(d.now(), s.Started), end: s, lost: i >= len(sessions),
			subject: fmt.Sprintf("Session %s · task %s · started %s", safe(s.ID), safe(s.Labels.Task), stamp(s.Started))})
	}
	d.confirmation = c
}

func (m *Model) endSession(s sessionhost.Session) tea.Cmd {
	d := m.detail()
	d.busy, d.output = true, "Ending the "+sessionHarness(s)+" session…"
	generation := m.generation
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, detailTimeout)
		defer cancel()
		return sessionEnded{generation, s, m.sessions.Kill(ctx, s.ID)}
	}
}

func (m *Model) acceptEnded(msg sessionEnded) tea.Cmd {
	if len(m.details) == 0 || msg.generation != m.generation || !m.detail().busy {
		return m.listSessions()
	}
	d := m.detail()
	d.busy = false
	name := sessionHarness(msg.session)
	lost := d.data.runs.Lost != nil && d.data.runs.Lost.Session == msg.session.ID
	switch {
	case msg.err == nil:
		d.output = name + " session ended"
	case errors.Is(msg.err, sessionhost.ErrNotFound):
		d.output = name + " session had already ended"
	case lost:
		d.output = "Could not end the lost " + name + " session. A process may still work in the run's checkout, or tmux did not answer. " +
			"End that process or check tmux, then press x again."
	default:
		d.output = "Could not end the " + name + " session. Return to it with r and exit the harness."
	}
	if msg.err == nil || errors.Is(msg.err, sessionhost.ErrNotFound) {
		m.live = slices.DeleteFunc(m.live, func(s sessionhost.Session) bool { return s.ID == msg.session.ID })
		m.refreshLiveRunViews()
		if lost {
			d.data.runs.Lost = nil
		}
	}
	return m.listSessions()
}

// ReturnDetached reopens the task after the person left its session
// running, and offers to return to it.
func (m *Model) ReturnDetached(s sessionhost.Session) {
	shortcut := "⏎ or r to return"
	if m.detail().panel == talks {
		shortcut = "⏎ to return to this session"
	}
	m.ReturnFromSession(nil, sessionHarness(s)+" is still running · "+shortcut)
	if !slices.ContainsFunc(m.live, func(l sessionhost.Session) bool { return l.ID == s.ID }) {
		m.live = append([]sessionhost.Session{s}, m.live...)
		m.refreshLiveRunViews()
	}
	m.detail().returnTo = s.ID
}

// age is how long ago a session started, by the view clock.
func age(now, at time.Time) string {
	d := now.Sub(at)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", d/time.Minute)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", d/time.Hour)
	default:
		return fmt.Sprintf("%dd ago", d/(24*time.Hour))
	}
}
