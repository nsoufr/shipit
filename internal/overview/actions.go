package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const detailTimeout = 4 * time.Second

type cardMover interface {
	MoveCard(context.Context, project.ID, tracking.TaskID, uint64, tracking.CardUpdate) (tracking.CardReceipt, error)
}

// taskUpdater replaces a task's editable fields at an expected revision.
type taskUpdater interface {
	UpdateTask(context.Context, project.ID, tracking.TaskID, uint64, tracking.TaskDraft) (tracking.Task, error)
}

type intent struct {
	move *tracking.CardUpdate
	// rename holds the task's current editable fields; only its title
	// changes.
	rename     *tracking.TaskDraft
	moveFlow   flow.Definition
	label      string
	subject    string
	at         detailLocation
	revision   uint64
	resolution tracking.InboxResolutionInput
	read       bool
	session    NativeHandoff
	dispatch   Dispatch
	task       tracking.Task
	// attach returns to a running session; end ends one.
	attach sessionhost.Session
	end    sessionhost.Session
	// reopen resumes a conversation.
	reopen Reopen
	// profile is the launch settings the harness starts with.
	profile string
	// note says how the harness of a dispatch or resume starts differently
	// than usual.
	note string
	// trigger is a card trigger, confirmed in its own box.
	trigger *trigger
}

type confirmation struct {
	items  []intent
	index  int
	scroll int
	chosen bool
	inputs []inputField
	values []string
	text   string
	output string
	// limit is the input size in bytes; zero is the 256-byte default.
	limit int
	// background is a dispatch that starts a background session.
	background  bool
	skillPicker bool
}

func (c *confirmation) digits() bool {
	return c.skillPicker || (len(c.items) > 0 && c.items[0].attach.ID == "" && c.items[0].end.ID == "")
}

type actionResult struct {
	generation uint64
	err        error
	success    string
}

func (m *Model) actions(d *detailState) *confirmation {
	c := &confirmation{}
	t := d.data.task
	base := intent{at: d.detailLocation, revision: t.Revision}
	switch d.panel {
	case inboxEntry:
		e := d.data.entry
		base.revision = e.Revision
		base.subject = fmt.Sprintf("Inbox %s · revision %d · %s", e.ID, e.Revision, safe(string(e.Kind)))
		if e.Read == nil {
			read := base
			read.label, read.read = "Acknowledge read", true
			c.items = append(c.items, read)
		}
		if e.Resolution == nil && e.Kind != tracking.InboxMissedTAD {
			for _, disposition := range []tracking.InboxDisposition{tracking.InboxAcknowledged, tracking.InboxDismissed} {
				resolve := base
				resolve.label = "Resolve · " + string(disposition)
				resolve.resolution.Disposition = disposition
				c.items = append(c.items, resolve)
			}
		}
		if e.Kind == tracking.InboxMissedTAD {
			c.output = "Use t to read this historical monitoring window."
		}
	case monitoring:
		c.output = "Historical monitoring windows are read-only."
	case native, talks:
		// The Conversations tab lists its native runs after the
		// conversations.
		status, run := d.data.native, d.index
		if d.panel == talks {
			status.Candidates = d.talkRunIDs(status.Candidates)
			run -= len(d.talkItems()) + len(d.liveRuns)
		}
		if d.selectedID() != "" && run >= 0 && (status.Last == nil || !status.Last.Held()) {
			base.label = "Open native session"
			base.session = NativeHandoff{ProjectID: d.owner, TaskID: t.ID, Revision: t.Revision, RunID: status.Candidates[run]}
			if status.Last != nil {
				base.session.Last = status.Last.AttemptID
			}
			base.subject = fmt.Sprintf("Task %s · revision %d · run %s · prior attempt %q",
				t.ID, t.Revision, base.session.RunID, base.session.Last)
			c.items = append(c.items, base)
		}
		c.output = "A verified run and available native ownership are required."
	case summary, preview:
		if _, ok := m.interactions.(cardMover); ok {
			c.items = append(c.items, m.moveAction(d))
		}
		if _, ok := m.interactions.(taskUpdater); ok && d.panel == summary {
			c.items = append(c.items, renameAction(d))
		}
		// Narrow terminals list the card triggers first.
		if triggers := m.detailTriggers(d); m.width < sidebarThreshold {
			c.items = append(triggers, c.items...)
		} else {
			c.items = append(c.items, triggers...)
		}
	default:
		c.output = "Open the task summary or a specific evidence subject to choose an action."
	}
	return c
}

func (m *Model) moveAction(d *detailState) intent {
	t := d.data.task
	definition := m.saved.flow.Definition
	if len(definition.Phases) == 0 {
		definition = flow.Default()
	}
	return intent{moveFlow: definition, label: "Move card", at: d.detailLocation, revision: t.Revision, move: &tracking.CardUpdate{},
		subject: fmt.Sprintf("Task %s · revision %d · %s/%s", t.ID, t.Revision, safe(string(t.Phase)), safe(string(t.Status)))}
}

// renameAction changes only the title. The other editable fields are the
// displayed task's, and its revision fences the write.
func renameAction(d *detailState) intent {
	t := d.data.task
	return intent{label: "Rename task", at: d.detailLocation, revision: t.Revision,
		rename:  &tracking.TaskDraft{Title: t.Title, Description: t.Description, Priority: t.Priority, Labels: slices.Clone(t.Labels)},
		subject: fmt.Sprintf("Task %s · revision %d · %s", t.ID, t.Revision, safe(t.Title))}
}

// prefill starts the input with the current title, keeping only the
// printable characters typing could enter.
func (i intent) prefill() string {
	if i.rename == nil {
		return ""
	}
	return appendLimited("", i.rename.Title, 256)
}

func (d *detailState) graphReady() bool {
	return d.data.graphErr == nil && d.data.graph.GraphRevision != ""
}

func (m *Model) keyPress(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key == "ctrl+c" {
		return tea.Quit
	}
	if m.menu != nil {
		return m.menuKey(key)
	}
	if len(m.details) == 0 {
		if m.searching {
			return m.searchKey(msg)
		}
		return m.key(key)
	}
	if m.detail().inputText(msg.Text) {
		return nil
	}
	if key == "q" {
		return tea.Quit
	}
	return m.detailKey(key)
}

func (d *detailState) inputText(text string) bool {
	c := d.confirmation
	if c == nil || !c.chosen || len(c.values) >= len(c.inputs) || text == "" {
		return false
	}
	c.addText(text)
	return true
}

func (c *confirmation) addText(text string) {
	c.text = appendLimited(c.text, text, max(256, c.limit))
}

func (m *Model) confirmKey(key string) tea.Cmd {
	d := m.detail()
	c := d.confirmation
	if key == "esc" {
		d.confirmation = nil
		return nil
	}
	if len(c.items) == 0 {
		return nil
	}
	if !c.chosen {
		if c.digits() {
			if digit := keyDigit(key); digit != 0 && digit <= len(c.items) {
				c.index, key = digit-1, "enter"
			}
		}
		switch key {
		case "up", "down":
			c.index = move(c.index, len(c.items), key)
		case "enter":
			if t := c.items[c.index].trigger; t != nil {
				d.confirmation, m.menu = nil, &triggerMenu{items: []trigger{*t}, chosen: true}
				return nil
			}
			if c.skillPicker {
				item := c.items[c.index]
				if !m.prepareSkill(d, &item.dispatch) {
					d.confirmation = nil
					return nil
				}
				c.items[c.index] = m.dispatchIntent(item.task, item.dispatch)
			}
			if item := c.items[c.index]; item.attach.ID != "" {
				m.attach, d.confirmation = item.attach, nil
				return tea.Quit
			}
			c.chosen = true
			if !c.skillPicker {
				c.inputs, c.text = c.items[c.index].fields(), c.items[c.index].prefill()
			}
		}
		return nil
	}
	switch key {
	case "up", "down", "pgup", "pgdown":
		step := 1
		if key == "pgup" || key == "pgdown" {
			step = max(1, m.height-5)
		}
		c.scroll = scrollBy(c.scroll, key, step)
		return nil
	}
	if len(c.values) < len(c.inputs) {
		switch key {
		case "backspace":
			_, n := utf8.DecodeLastRuneInString(c.text)
			c.text = c.text[:len(c.text)-n]
		case "ctrl+u":
			c.text = ""
		case "ctrl+j", "shift+enter", "alt+enter":
			// Only a prompt has lines.
			if c.limit > len(c.text) {
				c.text += "\n"
			}
		case "enter":
			if c.limit > 0 && strings.TrimSpace(c.text) == "" {
				c.output = "Enter a prompt to send"
				return nil
			}
			c.values, c.text = append(c.values, strings.TrimSpace(c.text)), ""
			if len(c.values) == 2 && c.items[c.index].move != nil {
				c.inputs[2].prompt = c.items[c.index].moveStatusPrompt(c.values[1])
			}
		}
		return nil
	}
	if c.items[c.index].dispatch.TaskID != "" {
		return m.launchKey(d, c, key)
	}
	if item := c.items[c.index]; item.reopen.Conversation.ID != "" {
		return m.reopenKey(d, item, key)
	}
	if key != "y" {
		return nil
	}
	req, err := c.items[c.index].withInput(c.values)
	if err != nil {
		c.output, c.values, c.text = err.Error(), nil, c.items[c.index].prefill()
		return nil
	}
	d.confirmation = nil
	if req.session.RunID != "" {
		m.handoff = req.session
		return tea.Quit
	}
	if req.end.ID != "" {
		return m.endSession(req.end)
	}
	d.busy, d.output = true, "Submitting exact displayed subject…"
	generation := m.generation
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, detailTimeout)
		defer cancel()
		return actionResult{generation: generation, err: req.submit(ctx, m.interactions), success: req.success()}
	}
}

// inputField is one operator input: its prompt and its short review label.
type inputField struct{ label, prompt string }

func (i intent) fields() []inputField {
	if i.session.RunID != "" || i.end.ID != "" || i.reopen.Conversation.ID != "" {
		return nil
	}
	if i.rename != nil {
		return []inputField{{"Title", "New title"}}
	}
	fields := []inputField{{"Actor", "Actor (audit label)"}}
	switch {
	case i.move != nil:
		return append(fields, inputField{"Phase", "Destination phase (use its name from the board)"},
			inputField{"Status", "Destination status"},
			inputField{"Summary", "Move summary (optional)"})
	case i.resolution.Disposition != "":
		return append(fields, inputField{"Note", "Resolution note (optional)"})
	default:
		return fields
	}
}

func (i intent) withInput(values []string) (intent, error) {
	if i.session.RunID != "" || i.end.ID != "" || i.reopen.Conversation.ID != "" {
		return i, nil
	}
	if i.rename != nil {
		return i.withTitle(values[0])
	}
	actor := values[0]
	if !tracking.ValidInboxActor(actor) {
		return intent{}, errors.New("Enter a nonempty actor audit label")
	}
	switch {
	case i.move != nil:
		update := tracking.CardUpdate{Actor: actor, Phase: tracking.Phase(values[1]), Status: tracking.Status(values[2]), Summary: values[3]}
		if !update.Valid(false) || !i.acceptsMoveStatus(values[1], values[2]) {
			return intent{}, errors.New("Enter a phase name and a supported status")
		}
		i.move = &update
	case i.resolution.Disposition != "":
		i.resolution.Actor, i.resolution.Note = actor, values[1]
	case i.read:
		i.resolution.Actor = actor

	}
	return i, nil
}

func (i intent) withTitle(title string) (intent, error) {
	switch {
	case title == "":
		return intent{}, errors.New("Enter a nonempty title")
	case title == i.rename.Title:
		return intent{}, errors.New("Enter a different title")
	}
	draft := *i.rename
	draft.Title = title
	i.rename = &draft
	return i, nil
}

func (i intent) success() string {
	switch {
	case i.move != nil:
		return "Card moved"
	case i.rename != nil:
		return "Task renamed"
	default:
		return "Decision recorded"
	}
}

func (i intent) submit(ctx context.Context, client interactions) error {
	switch {
	case i.rename != nil:
		_, err := client.(taskUpdater).UpdateTask(ctx, i.at.owner, i.at.task, i.revision, *i.rename)
		return err
	case i.move != nil:
		_, err := client.(cardMover).MoveCard(ctx, i.at.owner, i.at.task, i.revision, *i.move)
		return err
	case i.read:
		_, err := client.AcknowledgeInboxEntry(ctx, i.at.owner, i.at.entry, i.revision, i.resolution.Actor)
		return err
	default:
		_, err := client.ResolveInboxEntry(ctx, i.at.owner, i.at.entry, i.revision, i.resolution)
		return err
	}
}

func (m *Model) acceptAction(msg actionResult) tea.Cmd {
	if len(m.details) == 0 || msg.generation != m.generation || !m.detail().busy {
		return nil
	}
	d := m.detail()
	d.busy = false
	d.output = actionOutcome(msg.err, msg.success)
	return m.loadDetail()
}

func actionOutcome(err error, success string) string {
	switch {
	case err == nil:
		return success
	case errors.Is(err, daemon.ErrUncertainWrite), errors.Is(err, daemon.ErrNativeReply), errors.Is(err, context.DeadlineExceeded):
		return "Outcome uncertain. Inspect refreshed evidence or session status before choosing another action."
	case errors.Is(err, tracking.ErrConflict), errors.Is(err, tracking.ErrNotFound):
		return "Subject changed or was removed. Review refreshed evidence and choose again."
	case errors.Is(err, tracking.ErrNativeBusy):
		return "Native ownership is held. Inspect session status before reopening."
	case errors.Is(err, daemon.ErrUnavailable):
		return "Daemon disconnected. Reconnect and review current evidence."
	default:
		return "Action denied or failed. Review current evidence and CLI status."
	}
}

func (i intent) moveStatusPrompt(phase string) string {
	for _, p := range i.moveFlow.Phases {
		if p.Name == strings.TrimSpace(phase) {
			return "Status (" + strings.Join(p.EffectiveStatuses(), ", ") + ")"
		}
	}
	return "Status (" + strings.Join((flow.Phase{}).EffectiveStatuses(), ", ") + ")"
}

func (i intent) acceptsMoveStatus(phase, status string) bool {
	if !slices.Contains(i.moveFlow.Names(), phase) {
		return flow.ValidStatus(status)
	}
	return i.moveFlow.AllowsStatus(phase, status)
}
