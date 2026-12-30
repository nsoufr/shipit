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
// Conversations tab lists only the runs the daemon recorded.
func (m *Model) SetConversations(find ConversationFinder) { m.finder = find }

// Reopen is the explicit request, after review, to resume one of the
// task's conversations in a new session. With a run it is the conversation
// of that ended autopilot run, which the daemon finds itself: only the
// project, the task, the run and the revision are asked of it.
type Reopen struct {
	ProjectID    project.ID
	TaskID       tracking.TaskID
	Conversation conversations.Conversation
	// Phase is the task's canonical phase, whose launch settings apply.
	Phase tracking.Phase
	// Run and Revision are the reviewed run and its task's revision.
	Run      tracking.RunID
	Revision uint64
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
	// session. talkReady is a run whose verified conversation and workspace
	// are both there, so resuming it is offered.
	talkReady
	// talkReleased is a run the daemon lists as released.
	// Nothing else is evidence that a workspace was released: not a run
	// that is merely no candidate, nor one the status does not list.
	talkReleased
	// talkStranded is every other run: it has no continuation to offer.
	talkStranded
)

func (m *Model) talkState(d *detailState, c conversations.Conversation) talkState {
	status, run := d.data.runs, tracking.RunID(c.Run)
	_, live := m.liveSession(d, c)
	switch {
	case live:
		return talkLive
	case c.Run == "":
		return talkEnded
	case slices.Contains(d.talkRunIDs(status.Candidates), run):
		return talkReady
	case slices.Contains(status.Released, run):
		return talkReleased
	}
	return talkStranded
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
		return c.Run != "" && (old == "run/"+c.Run || slices.ContainsFunc(d.liveRuns, func(s sessionhost.Session) bool {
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
	default:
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
// autopilot runs among them, then the daemon runs that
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
	status := d.data.runs
	var runs []detailRow
	offset := len(d.talkItems())
	for i, session := range d.runSessions() {
		line := sessionHarness(session) + " · " + paint("live", sgrGreen) + " · run " + safe(session.Labels.Run)
		runs = append(runs, recordRow(offset+i == d.index, line))
	}
	offset += len(runs)
	for i, run := range d.unlistedRuns(status.Candidates) {
		runs = append(runs, recordRow(offset+i == d.index, agentHarness(status.CandidateDetails[run].Adapter)+" · "+paint("ready", sgrCyan)+" · run "+string(run)))
	}
	selectable := len(runs)
	for _, run := range d.unlistedRuns(status.Released) {
		runs = append(runs, textRow("Released · run "+string(run)+" · workspace released"))
	}
	status.History = d.unlistedRuns(status.History)
	runs = append(runs, daemonHistoryRows(status)...)
	if len(runs) == 0 && autopilot && d.complete() {
		// Every run is a conversation above: the section has nothing.
		return rows
	}
	rows = append(rows, headingRow("Daemon runs"))
	rows = append(rows, runs[:selectable]...)
	// True of the task, not only of the rows left here.
	if len(d.talkRunIDs(status.Candidates))+len(d.liveRuns) == 0 {
		rows = append(rows, textRow("No verified continuation with a ready workspace"))
	}
	return append(rows, runs[selectable:]...)
}

// History rows are display-only. The conversation selection still indexes
// only discovered transcripts, live runs and ready ones.
func daemonHistoryRows(status tracking.TaskRuns) []detailRow {
	var rows []detailRow
	if status.MoreCandidates || status.MoreReleased {
		rows = append(rows, textRow("More ready or released runs are recorded."))
	}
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

// talkKey handles Enter and r on the selected conversation or daemon run: a
// live one is shown at once; any other is reviewed, then resumed in a new
// session. An autopilot conversation is its run's: it is resumed by its run,
// so the daemon checks the run and holds its workspace, or explains why it
// cannot be. A released one opens nothing: its row already says why.
func (m *Model) talkKey(d *detailState) tea.Cmd {
	items, sessions := d.talkItems(), d.runSessions()
	if row := d.index - len(items); row >= 0 {
		if row < len(sessions) {
			m.attach = sessions[row]
			return tea.Quit
		}
		run := d.unlistedRuns(d.data.runs.Candidates)[row-len(sessions)]
		m.reviewRun(d, run, conversations.Conversation{Harness: d.data.runs.CandidateDetails[run].Adapter})
		return nil
	}
	c := items[d.index]
	switch m.talkState(d, c) {
	case talkLive:
		m.attach, _ = m.liveSession(d, c)
		return tea.Quit
	case talkReady:
		m.reviewRun(d, tracking.RunID(c.Run), c)
		return nil
	case talkStranded:
		d.confirmation = &confirmation{output: "This run cannot be reopened: " + d.strandedReason(tracking.RunID(c.Run)) + "."}
		return nil
	case talkReleased:
		return nil
	}
	request := Reopen{ProjectID: d.owner, TaskID: d.task, Conversation: c, Phase: d.data.task.Phase}
	d.confirmation = &confirmation{chosen: true, background: m.sessions != nil, items: []intent{{
		label:   "Resume " + Harness(c.Harness).Name() + " conversation",
		name:    conversationTitle(c),
		subject: fmt.Sprintf("Conversation %s · task %s · updated %s", safe(c.ID), d.task, stamp(c.Updated)),
		reopen:  request,
		note:    m.harnessNote(Harness(c.Harness)),
		profile: m.launchProfile(d.owner, Harness(c.Harness), request.Phase),
	}}}
	return nil
}

// strandedReason says what the daemon knows of a run it offers no
// continuation of.
func (d *detailState) strandedReason(run tracking.RunID) string {
	details, listed := d.data.runs.CandidateDetails[run]
	reason := details.State.Label()
	if !listed || reason == "" {
		return "the daemon lists no verified conversation with a ready workspace for it"
	}
	if details.Reason != "" {
		reason += " · " + safe(details.Reason)
	}
	return reason
}

// runNeedsTmux is why an ended run does not open without tmux: only the
// daemon can hold the run's workspace for a session, and it runs one in
// tmux.
const runNeedsTmux = "Reopening an autopilot run needs tmux 3 or later on PATH."

// reviewRun offers to resume the conversation of an ended autopilot run.
func (m *Model) reviewRun(d *detailState, run tracking.RunID, c conversations.Conversation) {
	if m.sessions == nil {
		d.confirmation = &confirmation{output: runNeedsTmux}
		return
	}
	t := d.data.task
	d.confirmation = &confirmation{chosen: true, background: true, items: []intent{{
		label:   "Resume " + Harness(c.Harness).Name() + " conversation",
		name:    safe(t.Title),
		subject: fmt.Sprintf("Autopilot run %s · task %s · revision %d", run, t.ID, t.Revision),
		reopen:  Reopen{ProjectID: d.owner, TaskID: d.task, Conversation: c, Phase: t.Phase, Run: run, Revision: t.Revision},
		note:    m.harnessNote(Harness(c.Harness)),
		profile: m.launchProfile(d.owner, Harness(c.Harness), t.Phase),
	}}}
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

// reopenLines explain a resume in its review box of the given inner width,
// which the directory fits as one token.
func reopenLines(c *confirmation, request Reopen, width int) []string {
	name := Harness(request.Conversation.Harness).Name()
	if request.Run != "" {
		return []string{"Resumes " + name + " in the run's own checkout, in a background session. " + sessionhost.ReturnKeys + " returns here and leaves it running.",
			"The daemon checks the run, its conversation and its checkout again. While the session is open, the card starts no autopilot run and the checkout is kept."}
	}
	where := " in " + pathTail(safe(request.Conversation.Dir), width)
	if c.background {
		return []string{"Resumes " + name + where + " in a background session. " + sessionhost.ReturnKeys + " returns here and leaves it running.",
			"Shipit checks the directory is still a worktree of this project. The daemon records the session and starts no daemon run."}
	}
	return []string{"Resumes " + name + where + " and returns on exit.",
		"Shipit checks the directory is still a worktree of this project, records nothing and starts no background run."}
}
