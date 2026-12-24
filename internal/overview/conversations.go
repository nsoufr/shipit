package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// ConversationFinder lists a task's harness conversations in its project's
// worktrees, newest first. It reads the harnesses' own stores and records
// nothing.
type ConversationFinder func(context.Context, project.ID, tracking.TaskID) ([]conversations.Conversation, error)

// SetConversations supplies the conversation finder. Without one the
// Conversations tab lists only daemon-recorded native runs.
func (m *Model) SetConversations(find ConversationFinder) { m.finder = find }

// Reopen is the explicit request, after review, to resume one of the
// task's conversations in a new session.
type Reopen struct {
	ProjectID    project.ID
	TaskID       tracking.TaskID
	Conversation conversations.Conversation
	// Phase is the task's canonical phase, whose launch settings apply.
	Phase tracking.Phase
}

// Reopen is nonzero only after a confirmed resume.
func (m *Model) Reopen() Reopen { return m.reopen }

type conversationsListed struct {
	owner project.ID
	task  tracking.TaskID
	items []conversations.Conversation
	err   error
}

// conversationTimeout bounds one read of the harness stores.
const conversationTimeout = 3 * time.Second

// listConversations reads the task's conversations with every task load.
func (m *Model) listConversations(d *detailState) tea.Cmd {
	if m.finder == nil || d.task == "" || d.panel >= inbox {
		return nil
	}
	owner, task := d.owner, d.task
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, conversationTimeout)
		defer cancel()
		items, err := m.finder(ctx, owner, task)
		if ctx.Err() == context.DeadlineExceeded {
			err = conversations.ErrPartial
		}
		return conversationsListed{owner, task, items, err}
	}
}

// acceptConversations gives every open view of the task the new list.
func (m *Model) acceptConversations(msg conversationsListed) {
	for i := range m.details {
		d := &m.details[i]
		if d.owner == msg.owner && d.task == msg.task {
			var old string
			if d.panel == talks && d.index >= len(d.talkItems()) {
				old = d.selectedID()
			}
			d.talks = &msg
			d.restoreSelection(old)
			// A run row that left because its conversation is now listed
			// hands the cursor to that conversation.
			if old != "" && d.index < 0 {
				d.index = d.talkOf(old)
			}
		}
	}
}

// liveSession is the running session of a conversation, if any.
func (m *Model) liveSession(d *detailState, c conversations.Conversation) (sessionhost.Session, bool) {
	sessions := m.taskSessions(d.owner, d.task)
	i := slices.IndexFunc(sessions, func(s sessionhost.Session) bool {
		return matchesConversation(s, c)
	})
	if i < 0 {
		return sessionhost.Session{}, false
	}
	return sessions[i], true
}

// matchesConversation pairs a running session with its transcript by the
// conversation ID, the dispatch token or, for an autopilot run, the run.
func matchesConversation(s sessionhost.Session, c conversations.Conversation) bool {
	return s.Labels.Harness == c.Harness &&
		(s.Labels.Conversation != "" && s.Labels.Conversation == c.ID ||
			s.Labels.DispatchToken != "" && s.Labels.DispatchToken == c.DispatchToken ||
			s.Labels.Run != "" && s.Labels.Run == c.Run)
}

// talkState is what a listed conversation is and so what Enter does on it.
type talkState int

const (
	// talkEnded is a dispatched conversation without a session, which
	// takes the plain resume review.
	talkEnded talkState = iota
	// talkLive has a running session, whatever started the conversation.
	talkLive
	// The other states are those of an autopilot conversation without a
	// session. talkReady is a current verified native candidate whose
	// review is offered: native ownership is not held.
	talkReady
	// talkReleased is a run the daemon's native status lists as released.
	// Nothing else is evidence that a workspace was released: not a run
	// that is merely no candidate, nor one the status does not list.
	talkReleased
	// talkStranded is every other run: it has no continuation to offer.
	talkStranded
)

func (m *Model) talkState(d *detailState, c conversations.Conversation) talkState {
	status, run := d.data.native, tracking.RunID(c.Run)
	_, live := m.liveSession(d, c)
	switch {
	case live:
		return talkLive
	case c.Run == "":
		return talkEnded
	case slices.Contains(d.talkRunIDs(status.Candidates), run) && (status.Last == nil || !status.Last.Held()):
		return talkReady
	case slices.Contains(status.Released, run):
		return talkReleased
	}
	return talkStranded
}

// releasedTalk reports that the Conversations tab's selection is a
// released autopilot conversation, on which no key opens anything: its
// row already says why.
func (m *Model) releasedTalk(d *detailState) bool {
	items := d.talkItems()
	return d.panel == talks && d.index >= 0 && d.index < len(items) && m.talkState(d, items[d.index]) == talkReleased
}

// complete reports a conversation list that was read whole.
func (d *detailState) complete() bool { return d.talks != nil && d.talks.err == nil }

// runSessions are the live daemon runs the Conversations tab lists under
// the daemon's runs: those without a conversation in a complete list.
func (d *detailState) runSessions() []sessionhost.Session {
	if !d.complete() {
		return d.liveRuns
	}
	return slices.DeleteFunc(slices.Clone(d.liveRuns), func(s sessionhost.Session) bool {
		return slices.ContainsFunc(d.talks.items, func(c conversations.Conversation) bool { return matchesConversation(s, c) })
	})
}

// unlistedRuns are the runs of ids without a session that the tab lists
// under the daemon's runs: those without a conversation in a complete list.
// A partial, failed or unread list hides no run.
func (d *detailState) unlistedRuns(ids []tracking.RunID) []tracking.RunID {
	ids = d.talkRunIDs(ids)
	if !d.complete() {
		return ids
	}
	return slices.DeleteFunc(slices.Clone(ids), func(run tracking.RunID) bool {
		return slices.ContainsFunc(d.talks.items, func(c conversations.Conversation) bool { return c.Run == string(run) })
	})
}

// talkOf is the conversation that stands for the run row with the item ID
// old, or -1.
func (d *detailState) talkOf(old string) int {
	return slices.IndexFunc(d.talkItems(), func(c conversations.Conversation) bool {
		return c.Run != "" && (old == "native/"+c.Run || slices.ContainsFunc(d.liveRuns, func(s sessionhost.Session) bool {
			return old == "live/"+s.ID && matchesConversation(s, c)
		}))
	})
}

// talkHint names what Enter and r do on the selected row of the
// Conversations tab, or nothing when the row is offered nothing.
func (m *Model) talkHint(d *detailState) []keyHint {
	action, items := "", d.talkItems()
	switch run := d.index - len(items); {
	case d.selectedID() == "":
	case run < 0:
		action = map[talkState]string{talkEnded: "resume", talkLive: "attach", talkReady: "open run"}[m.talkState(d, items[d.index])]
	case run < len(d.runSessions()):
		action = "attach"
	case len(m.actions(d).items) != 0:
		action = "open run"
	}
	if action == "" {
		return nil
	}
	return []keyHint{{"⏎ / r", action}}
}

func (c conversationsListed) partial() bool {
	return errors.Is(c.err, conversations.ErrPartial) || errors.Is(c.err, context.DeadlineExceeded)
}

func conversationTitle(c conversations.Conversation) string {
	if title := safe(c.Title); title != "" {
		return title
	}
	return safe(c.Summary)
}

// talkGlyph is the two columns before a conversation's harness: the live
// mark, else the mark of an autopilot conversation, else nothing, so the
// harness names stay aligned.
func talkGlyph(state talkState, autopilot bool) string {
	switch {
	case state == talkLive:
		return paint("●", sgrGreen) + " "
	case autopilot:
		return paint("◇", sgrFaint) + " "
	}
	return "  "
}

// talkLines are a conversation's first line and its last, which says where
// to find it. An autopilot conversation names its origin after the harness,
// ends with its state and is found by its run; a released one says instead
// why nothing opens.
func (m *Model) talkLines(d *detailState, c conversations.Conversation) (first, where string) {
	state := m.talkState(d, c)
	first = talkGlyph(state, c.Run != "") + Harness(c.Harness).Name()
	where = safe(c.Dir) + " · " + safe(c.ID)
	if c.Run != "" {
		first += " · autopilot"
		run := []rune(safe(c.Run))
		where = "run " + string(run[:min(len(run), 12)]) + " · " + safe(c.ID)
	}
	first += " · " + age(d.now(), c.Updated)
	switch state {
	case talkLive:
		first += " · " + paint("live", sgrGreen)
	case talkReady:
		first += " · " + paint("ready", sgrCyan)
	case talkReleased:
		first += paint(" · released", sgrFaint)
		where = "cannot be resumed · workspace released"
	case talkStranded:
		first += paint(" · no continuation", sgrFaint)
	}
	return first, where
}

// talkRows lists the task's conversations, newest first, those of
// autopilot runs among them, then the daemon-recorded native runs that
// have no conversation in the list.
func (m *Model) talkRows(d *detailState) []detailRow {
	heading := paint("Conversations", sgrBold)
	if d.complete() {
		heading += paint(fmt.Sprintf(" · %d", len(d.talks.items)), sgrFaint)
	}
	rows := []detailRow{textRow(heading)}
	switch {
	case m.finder == nil:
		rows = append(rows, textRow("Conversation discovery is unavailable here."))
	case d.talks == nil:
		rows = append(rows, textRow("Looking for conversations…"))
	case d.talks.partial():
		rows = append(rows, textRow("Conversation results are partial. Press r to reload without a selection."))
	case d.talks.err != nil:
		rows = append(rows, textRow("Conversations could not be read. Press r to reload."))
	case len(d.talks.items) == 0:
		rows = append(rows, textRow("No Claude or Codex conversation names this task."))
	}
	autopilot := false
	for i, c := range d.talkItems() {
		selected := i == d.index
		autopilot = autopilot || c.Run != ""
		first, last := m.talkLines(d, c)
		rows = append(rows, recordRow(selected, first))
		// The glyph's two columns indent the lines beneath the harness.
		if title := conversationTitle(c); title != "" {
			summary := nestedRow(nestedRow(textRow(paint("“"+title+"”", sgrFaint))))
			summary.selected = selected
			rows = append(rows, summary)
		}
		where := nestedRow(nestedRow(textRow(paint(last, sgrFaint))))
		where.selected = selected
		rows = append(rows, where)
	}

	// A run whose conversation is listed above is not repeated here.
	status := d.data.native
	var runs []detailRow
	offset := len(d.talkItems())
	for i, session := range d.runSessions() {
		line := sessionHarness(session) + " · " + paint("live", sgrGreen) + " · run " + safe(session.Labels.Run)
		runs = append(runs, recordRow(offset+i == d.index, line))
	}
	offset += len(runs)
	for i, run := range d.unlistedRuns(status.Candidates) {
		runs = append(runs, recordRow(offset+i == d.index, "Native · run "+string(run)))
	}
	selectable := len(runs)
	for _, run := range d.unlistedRuns(status.Released) {
		runs = append(runs, textRow("Released · run "+string(run)+" · workspace released"))
	}
	status.History = d.unlistedRuns(status.History)
	runs = append(runs, daemonHistoryRows(status)...)
	held := status.Last != nil && status.Last.Held()
	if len(runs) == 0 && !held && autopilot && d.complete() {
		// Every run is a conversation above: the section has nothing.
		return rows
	}
	rows = append(rows, headingRow("Daemon-recorded native runs"))
	if held {
		rows = append(rows, textRow("Native ownership is held. Inspect shipit session status."))
	}
	rows = append(rows, runs[:selectable]...)
	// True of the task, not only of the rows left here.
	if len(d.talkRunIDs(status.Candidates))+len(d.liveRuns) == 0 {
		rows = append(rows, textRow("No verified continuation with a ready workspace"))
	}
	return append(rows, runs[selectable:]...)
}

// History rows are display-only. The conversation selection still indexes
// only discovered transcripts and verified native targets.
func daemonHistoryRows(status tracking.NativeStatus) []detailRow {
	var rows []detailRow
	for _, run := range status.History {
		details := status.CandidateDetails[run]
		rows = append(rows, textRow(agentHarness(details.Adapter)+" · "+details.State.Label()+" · run "+string(run)))
	}
	if status.MoreHistory {
		rows = append(rows, textRow("More daemon runs are recorded."))
	}
	return rows
}

func (d *detailState) talkItems() []conversations.Conversation {
	if d.talks == nil {
		return nil
	}
	return d.talks.items
}

// talkKey handles Enter and r on the selected conversation or native run:
// a live conversation is shown at once; a dispatched one is reviewed, then
// resumed in a new session; a native run, and an autopilot conversation,
// which is that run's transcript, take the run's verified native review
// or, without one, an explanation. A released autopilot conversation opens
// nothing. An autopilot conversation never takes the plain resume, which
// would bypass the native ownership checks.
func (m *Model) talkKey(d *detailState) tea.Cmd {
	items := d.talkItems()
	if m.releasedTalk(d) {
		return nil
	}
	if sessions, live := d.runSessions(), d.index-len(items); live >= 0 && live < len(sessions) {
		m.attach = sessions[live]
		return tea.Quit
	}
	if d.index < len(items) {
		if s, live := m.liveSession(d, items[d.index]); live {
			m.attach = s
			return tea.Quit
		}
	}
	if d.index >= len(items) || items[d.index].Run != "" {
		d.confirmation = m.actions(d)
		if len(d.confirmation.items) > 0 {
			d.confirmation.chosen = true
		}
		return nil
	}
	c := items[d.index]
	request := Reopen{ProjectID: d.owner, TaskID: d.task, Conversation: c, Phase: d.data.task.Phase}
	d.confirmation = &confirmation{chosen: true, background: m.sessions != nil, items: []intent{{
		label:   "Resume " + Harness(c.Harness).Name() + " conversation",
		subject: fmt.Sprintf("Conversation %s · task %s · updated %s", safe(c.ID), d.task, stamp(c.Updated)),
		reopen:  request,
		note:    m.harnessNote(Harness(c.Harness)),
		profile: m.launchProfile(d.owner, Harness(c.Harness), request.Phase),
	}}}
	return nil
}

// reopenKey launches the reviewed resume with Enter or y.
func (m *Model) reopenKey(d *detailState, item intent, key string) tea.Cmd {
	if key != "enter" && key != "y" {
		return nil
	}
	d.confirmation = nil
	m.reopen = item.reopen
	return tea.Quit
}

// reopenLines explain a resume in its review box.
func reopenLines(c *confirmation, request Reopen) []string {
	name := Harness(request.Conversation.Harness).Name()
	where := " in " + safe(request.Conversation.Dir)
	if c.background {
		return []string{"Resumes " + name + where + " in a background session. " + sessionhost.ReturnKeys + " returns here and leaves it running.",
			"Shipit checks the directory is still a worktree of this project. The daemon records the session and starts no daemon run."}
	}
	return []string{"Resumes " + name + where + " and returns on exit.",
		"Shipit checks the directory is still a worktree of this project, records nothing and starts no background run."}
}
