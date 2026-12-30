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
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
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
	// move opens the Move card picker instead of a review.
	move bool
	// rename holds the task's current editable fields; only its title
	// changes.
	rename *tracking.TaskDraft
	label  string
	// name is what the subject is called: the task's title or the entry's
	// message. The box opens with it and keeps the subject under it.
	name       string
	subject    string
	at         detailLocation
	revision   uint64
	resolution tracking.InboxResolutionInput
	read       bool
	dispatch   Dispatch
	task       tracking.Task
	// attach returns to a running session; end ends one.
	attach sessionhost.Session
	end    sessionhost.Session
	// lost says that end is a session tmux does not list.
	lost bool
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
		base.name = nameOf(e.Message)
		base.subject = fmt.Sprintf("Inbox %s · revision %d · %s", e.ID, e.Revision, safe(string(e.Kind)))
		if e.Read == nil {
			read := base
			read.label, read.read = "Acknowledge read", true
			c.items = append(c.items, read)
		}
		if e.Resolution == nil {
			for _, disposition := range []tracking.InboxDisposition{tracking.InboxAcknowledged, tracking.InboxDismissed} {
				resolve := base
				resolve.label = "Resolve · " + string(disposition)
				resolve.resolution.Disposition = disposition
				c.items = append(c.items, resolve)
			}
		}
	case summary, preview:
		if _, ok := m.interactions.(cardMover); ok {
			move := base
			move.label, move.move = "Move card", true
			c.items = append(c.items, move)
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

// renameAction changes only the title. The other editable fields are the
// displayed task's, and its revision fences the write.
func renameAction(d *detailState) intent {
	t := d.data.task
	return intent{label: "Rename task", at: d.detailLocation, revision: t.Revision, name: safe(t.Title),
		rename:  &tracking.TaskDraft{Title: t.Title, Description: t.Description, Priority: t.Priority, Labels: slices.Clone(t.Labels)},
		subject: fmt.Sprintf("Task %s · revision %d · %s", t.ID, t.Revision, safe(t.Title))}
}

// nameOf is the first line of recorded text as a name, sanitised and cut
// like a card title.
func nameOf(text string) string {
	line, _, _ := strings.Cut(safe(text), "\n")
	return ansi.Truncate(strings.TrimSpace(line), 60, "…")
}

// prefill starts the input with the current title, or with the actor of
// the session, keeping only the printable characters typing could enter.
func (m *Model) prefill(i intent) string {
	switch fields := i.fields(); {
	case i.rename != nil:
		return appendLimited("", i.rename.Title, 256)
	case len(fields) != 0 && fields[0].label == "Actor":
		return appendLimited("", m.actorLabel(), 256)
	}
	return ""
}

// actorLabel is the audit label inbox actions start with: the last one
// entered in this session, before that $USER, else overview.
func (m *Model) actorLabel() string {
	if strings.TrimSpace(m.actor) == "" {
		return "overview"
	}
	return m.actor
}

func (d *detailState) graphReady() bool {
	return d.data.graphErr == nil && d.data.graph.GraphRevision != ""
}

func (m *Model) keyPress(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key == "ctrl+c" || (key == "q" && m.terminalTooSmall()) {
		return tea.Quit
	}
	if m.batch != nil {
		return m.batchKey(key)
	}
	if m.move != nil {
		return m.moveKey(msg)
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
			if c.items[c.index].move {
				m.openTaskMove(d)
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
				c.inputs, c.text = c.items[c.index].fields(), m.prefill(c.items[c.index])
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
			value := strings.TrimSpace(c.text)
			if c.inputs[len(c.values)].label == "Actor" && tracking.ValidInboxActor(value) {
				m.actor = value
			}
			c.values, c.text = append(c.values, value), ""
		}
		return nil
	}
	if c.items[c.index].dispatch.TaskID != "" {
		return m.launchKey(d, c, key)
	}
	if item := c.items[c.index]; item.reopen.TaskID != "" {
		return m.reopenKey(d, item, key)
	}
	// Enter launches and resumes a session. Every other action needs y.
	if key != "y" {
		return nil
	}
	req, err := c.items[c.index].withInput(c.values)
	if err != nil {
		c.output, c.values, c.text = err.Error(), nil, m.prefill(c.items[c.index])
		return nil
	}
	d.confirmation = nil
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
	if i.end.ID != "" || i.reopen.TaskID != "" {
		return nil
	}
	if i.rename != nil {
		return []inputField{{"Title", "New title"}}
	}
	fields := []inputField{{"Actor", "Actor (audit label)"}}
	if i.resolution.Disposition != "" {
		fields = append(fields, inputField{"Note", "Resolution note (optional)"})
	}
	return fields
}

func (i intent) withInput(values []string) (intent, error) {
	if i.end.ID != "" || i.reopen.TaskID != "" {
		return i, nil
	}
	if i.rename != nil {
		return i.withTitle(values[0])
	}
	actor := values[0]
	if !tracking.ValidInboxActor(actor) {
		return intent{}, errors.New("Enter a nonempty actor audit label")
	}
	i.resolution.Actor = actor
	if i.resolution.Disposition != "" {
		i.resolution.Note = values[1]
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
	if i.rename != nil {
		return "Task renamed"
	}
	return "Decision recorded"
}

func (i intent) submit(ctx context.Context, client interactions) error {
	switch {
	case i.rename != nil:
		_, err := client.(taskUpdater).UpdateTask(ctx, i.at.owner, i.at.task, i.revision, *i.rename)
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
	case errors.Is(err, daemon.ErrUncertainWrite), errors.Is(err, context.DeadlineExceeded):
		return "Outcome uncertain. Inspect refreshed evidence before choosing another action."
	case errors.Is(err, tracking.ErrConflict), errors.Is(err, tracking.ErrNotFound):
		return "Subject changed or was removed. Review refreshed evidence and choose again."
	case errors.Is(err, daemon.ErrUnavailable):
		return "Daemon disconnected. Reconnect and review current evidence."
	default:
		return "Action denied or failed. Review current evidence and CLI status."
	}
}
