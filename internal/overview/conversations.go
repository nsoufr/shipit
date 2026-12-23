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
	ProjectName  string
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
	if m.finder == nil || !d.projectSession() && (d.task == "" || d.panel >= inbox) {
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
		if d.owner == msg.owner && d.task == msg.task && (msg.task != "" || d.projectSession()) {
			var old string
			if d.panel == projectTalks || d.panel == talks && d.index >= len(d.talkItems()) {
				old = d.selectedID()
			}
			d.talks = &msg
			d.restoreSelection(old)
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

func matchesConversation(s sessionhost.Session, c conversations.Conversation) bool {
	return s.Labels.Harness == c.Harness &&
		(s.Labels.Conversation != "" && s.Labels.Conversation == c.ID ||
			s.Labels.DispatchToken != "" && s.Labels.DispatchToken == c.DispatchToken)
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

// talkRows lists the task's conversations, newest first, then its
// daemon-recorded native runs.
func (m *Model) talkRows(d *detailState) []detailRow {
	rows := []detailRow{headingRow("Conversations in this project's worktrees")}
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
		if d.projectSession() {
			rows = append(rows, textRow("No project session conversations in this project's worktrees."))
		} else {
			rows = append(rows, textRow("No Claude or Codex conversation names this task in the project's worktrees."))
		}
	}
	for i, c := range d.talkItems() {
		selected := i == d.index
		line := Harness(c.Harness).Name() + " · " + age(d.now(), c.Updated)
		if _, live := m.liveSession(d, c); live {
			line = paint("●", sgrGreen) + " " + line + " · " + paint("live", sgrGreen)
		}
		rows = append(rows, recordRow(selected, line))
		if title := conversationTitle(c); title != "" {
			summary := nestedRow(textRow(paint("“"+title+"”", sgrFaint)))
			summary.selected = selected
			rows = append(rows, summary)
		}
		where := nestedRow(textRow(paint(safe(c.Dir)+" · "+safe(c.ID), sgrFaint)))
		where.selected = selected
		rows = append(rows, where)
	}
	if d.projectSession() {
		return rows
	}
	rows = append(rows, headingRow("Daemon-recorded native runs"))
	status := d.data.native
	if last := status.Last; last != nil && last.Held() {
		rows = append(rows, textRow("Native ownership is held. Inspect shipit session status."))
	}
	offset := len(d.talkItems())
	for i, session := range d.liveRuns {
		line := sessionHarness(session) + " · " + paint("live", sgrGreen) + " · run " + safe(session.Labels.Run)
		rows = append(rows, recordRow(offset+i == d.index, line))
	}
	offset += len(d.liveRuns)
	status.Candidates = d.talkRunIDs(status.Candidates)
	status.Released = d.talkRunIDs(status.Released)
	status.History = d.talkRunIDs(status.History)
	for i, run := range status.Candidates {
		rows = append(rows, recordRow(offset+i == d.index, "Native · run "+string(run)))
	}
	if len(status.Candidates)+len(d.liveRuns) == 0 {
		rows = append(rows, textRow("No verified continuation with a ready workspace"))
	}
	for _, run := range status.Released {
		rows = append(rows, textRow("Released · run "+string(run)+" · workspace released"))
	}
	return append(rows, daemonHistoryRows(status)...)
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
// a live conversation is shown at once; another is reviewed, then resumed
// in a new session; a native run takes its verified native review.
func (m *Model) talkKey(d *detailState) tea.Cmd {
	items := d.talkItems()
	if live := d.index - len(items); live >= 0 && live < len(d.liveRuns) {
		m.attach = d.liveRuns[live]
		return tea.Quit
	}
	if d.index >= len(items) {
		d.confirmation = m.actions(d)
		if len(d.confirmation.items) > 0 {
			d.confirmation.chosen = true
		}
		return nil
	}
	c := items[d.index]
	if s, live := m.liveSession(d, c); live {
		m.attach = s
		return tea.Quit
	}
	request := Reopen{ProjectID: d.owner, TaskID: d.task, Conversation: c, Phase: d.data.task.Phase}
	subject := fmt.Sprintf("Conversation %s · task %s · updated %s", safe(c.ID), d.task, stamp(c.Updated))
	if d.projectSession() {
		request.ProjectName = m.boardName(d)
		subject = fmt.Sprintf("Conversation %s · project %s · updated %s", safe(c.ID), d.owner, stamp(c.Updated))
	}
	d.confirmation = &confirmation{chosen: true, background: m.sessions != nil, items: []intent{{
		label:   "Resume " + Harness(c.Harness).Name() + " conversation",
		subject: subject,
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
			"Shipit checks the directory is still a worktree of this project, records nothing and starts no daemon run."}
	}
	return []string{"Resumes " + name + where + " and returns on exit.",
		"Shipit checks the directory is still a worktree of this project, records nothing and starts no background run."}
}
