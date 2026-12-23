package overview

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

// moveNoteLimit is the note's size in bytes: the card summary limit of
// tracking (maxDecisionNote), which is not exported.
const moveNoteLimit = 4096

// The summaries of a move and its undo when the person adds no note.
const (
	moveSummary = "Moved from the overview."
	undoSummary = "Undo the move from the overview."
)

// position is where a card is: its phase and status.
type position struct {
	phase  tracking.Phase
	status tracking.Status
}

// text is a position as the picker and the result line show it.
func (p position) text() string {
	return phaseName(p.phase) + " · " + safe(labelForStatus(p.status).name)
}

// movePicker is the open Move card picker: the displayed card, the phases
// it can go to and the chosen destination. The card's own phase leads the
// phases when the flow no longer has it.
type movePicker struct {
	card   cardSubject
	view   tracking.FlowView
	phases []flow.Phase
	// own is the card's phase among phases; gone marks it as a phase the
	// flow no longer has, which can be left but not chosen again.
	own  int
	gone bool
	// phase and status are the chosen destination: an index of phases and
	// of statuses().
	phase, status int
	note          string
	editing       bool
	// boxed draws the picker in the box of an open task.
	boxed bool
}

func newMovePicker(view tracking.FlowView, card cardSubject, boxed bool) *movePicker {
	p := &movePicker{card: card, view: view, phases: view.Definition.Phases, boxed: boxed}
	if len(p.phases) == 0 {
		p.phases = flow.Default().Phases
	}
	p.own = slices.IndexFunc(p.phases, func(phase flow.Phase) bool { return phase.Name == string(card.phase) })
	if p.own < 0 {
		p.own, p.gone = 0, true
		p.phases = append([]flow.Phase{{Name: string(card.phase)}}, p.phases...)
	}
	p.choosePhase(p.own)
	return p
}

// statuses lists what the chosen phase offers: its declared statuses, led
// by the card's status on the card's own phase when the phase does not
// declare it. A phase the flow no longer has offers only the card's status.
func (p *movePicker) statuses() []tracking.Status {
	if p.gone && p.phase == p.own {
		return []tracking.Status{p.card.status}
	}
	names := p.phases[p.phase].EffectiveStatuses()
	if len(names) == 0 {
		names = flow.Phase{}.EffectiveStatuses()
	}
	var list []tracking.Status
	for _, name := range names {
		list = append(list, tracking.Status(name))
	}
	if p.phase == p.own && !slices.Contains(list, p.card.status) {
		list = append([]tracking.Status{p.card.status}, list...)
	}
	return list
}

// choosePhase chooses a phase and its status: the card's status on the
// card's own phase, else queued, else the phase's first status.
func (p *movePicker) choosePhase(index int) {
	p.phase = index
	status := tracking.StatusQueued
	if index == p.own {
		status = p.card.status
	}
	p.status = max(0, slices.Index(p.statuses(), status))
}

func (p *movePicker) from() position { return position{p.card.phase, p.card.status} }

func (p *movePicker) to() position {
	return position{tracking.Phase(p.phases[p.phase].Name), p.statuses()[p.status]}
}

// summary is the move's audit summary: the note, or the standard text.
func (p *movePicker) summary() string {
	if note := strings.TrimSpace(p.note); note != "" {
		return note
	}
	return moveSummary
}

// autopilot says what happens to the card at the chosen destination.
func (p *movePicker) autopilot() string {
	to := p.to()
	if to.status != tracking.StatusQueued {
		return "Nothing starts: only queued cards are picked up"
	}
	name := phaseName(to.phase)
	switch label := p.view.AutopilotLabel(to.phase); {
	case p.phases[p.phase].Autopilot == nil || label == "":
		return name + " has no autopilot · nothing starts by itself"
	case label == "on":
		return name + " autopilot is on · waits for autopilot order"
	default:
		return name + " autopilot is " + label + " · nothing starts by itself"
	}
}

// movable is the selected board card when g can move it: the client moves
// cards, the board is live and no move is pending.
func (m *Model) movable() (cardSubject, bool) {
	card, ok := m.selectedCard()
	_, mover := m.interactions.(cardMover)
	return card, ok && mover && m.loadErr == nil && !m.movePending
}

// openBoardMove opens the picker for the selected board card.
func (m *Model) openBoardMove() {
	if card, ok := m.movable(); ok {
		m.move = newMovePicker(m.saved.flow, card, false)
	}
}

// openTaskMove opens the picker for the open task.
func (m *Model) openTaskMove(d *detailState) {
	t := d.data.task
	m.move = newMovePicker(d.flow, cardSubject{d.owner, t.ID, safe(t.Title), t.Phase, t.Status, t.Revision}, true)
}

// moveKey handles every key while the picker is open.
func (m *Model) moveKey(msg tea.KeyPressMsg) tea.Cmd {
	p, key := m.move, msg.String()
	if p.editing {
		switch key {
		case "esc":
			p.editing = false
		case "enter":
			return m.submitMove()
		case "backspace":
			_, n := utf8.DecodeLastRuneInString(p.note)
			p.note = p.note[:len(p.note)-n]
		case "ctrl+u":
			p.note = ""
		default:
			p.addNote(msg.Text)
		}
		return nil
	}
	switch key {
	case "esc":
		m.move = nil
	case "q":
		return tea.Quit
	case "enter":
		return m.submitMove()
	case "n":
		p.editing = true
	case "left", "right":
		// A phase the flow no longer has is not chosen again.
		first, step := 0, 1
		if p.gone && p.phase != p.own {
			first = 1
		}
		if key == "left" {
			step = -1
		}
		if next := clamp(p.phase+step, first, len(p.phases)-1); next != p.phase {
			p.choosePhase(next)
		}
	case "up", "down":
		p.status = move(p.status, len(p.statuses()), key)
	default:
		if digit := keyDigit(key); digit != 0 && digit <= len(p.statuses()) {
			p.status = digit - 1
		}
	}
	return nil
}

// typingNote reports whether the picker's note is collecting text.
func (m *Model) typingNote() bool {
	return m.move != nil && m.move.editing
}

// addNote adds typed or pasted text to the note while it is edited.
func (p *movePicker) addNote(text string) {
	if p.editing {
		p.note = appendLimited(p.note, text, moveNoteLimit)
	}
}

// boardMove is one move sent from the board: the card at the revision it
// is sent at, where it was and where it goes. undo marks the move back.
type boardMove struct {
	card     cardSubject
	from, to position
	summary  string
	undo     bool
}

// moveDone is the daemon's reply to a board move.
type moveDone struct {
	boardMove
	revision uint64
	err      error
}

// moveCard sends one move, fenced by the card's displayed revision.
func (m *Model) moveCard(card cardSubject, to position, summary string) (tracking.CardReceipt, error) {
	ctx, cancel := context.WithTimeout(m.ctx, detailTimeout)
	defer cancel()
	return m.interactions.(cardMover).MoveCard(ctx, card.owner, card.task, card.revision,
		tracking.CardUpdate{Phase: to.phase, Status: to.status, Actor: triggerActor, Summary: summary})
}

// submitMove applies the displayed move and closes the picker. It does
// nothing while the destination is where the card is.
func (m *Model) submitMove() tea.Cmd {
	p := m.move
	from, to := p.from(), p.to()
	if from == to {
		return nil
	}
	m.move = nil
	if !p.boxed {
		return m.sendMove(boardMove{card: p.card, from: from, to: to, summary: p.summary()})
	}
	d := m.detail()
	d.busy, d.output = true, "Moving the displayed card…"
	generation, summary := m.generation, p.summary()
	return func() tea.Msg {
		_, err := m.moveCard(p.card, to, summary)
		return actionResult{generation: generation, err: err, success: "Moved to " + to.text()}
	}
}

// sendMove sends a board move and fences further moves until its reply.
func (m *Model) sendMove(move boardMove) tea.Cmd {
	m.movePending = true
	return func() tea.Msg {
		receipt, err := m.moveCard(move.card, move.to, move.summary)
		return moveDone{boardMove: move, revision: receipt.Task.Revision, err: err}
	}
}

// movedLine is the result line of a board move that succeeded, kept to fit
// it to the terminal again after a resize.
type movedLine struct {
	to    position
	title string
}

// say shows a result line. The undo belongs to the line that offers it, so
// any other line withdraws it.
func (m *Model) say(line string) {
	m.result, m.moved, m.undo = line, nil, nil
}

// fitMoved draws the result line of a move within the terminal's width:
// the destination, the card's title and, while the undo is offered, its
// hint. The title is shortened or left out to keep the hint whole, and a
// terminal too narrow for the hint withdraws the undo.
func (m *Model) fitMoved() {
	if m.moved == nil {
		return
	}
	head, between, hint := "✓ Moved to "+m.moved.to.text(), " · ", "   "+m.keyHints("u", "undo")
	room := m.width - ansi.StringWidth(head)
	if room < ansi.StringWidth(hint) {
		m.undo = nil
	}
	if m.undo == nil {
		hint = ""
	}
	m.result = m.tint(head, toneSuccess)
	if room -= ansi.StringWidth(hint) + ansi.StringWidth(between); room > 0 {
		if title := ansi.Truncate(m.moved.title, min(room, 40), "…"); title != "…" {
			m.result += m.tint(between+title, toneDim)
		}
	}
	m.result += hint
}

// acceptMove shows the result line of a board move, offers its undo while
// the board has the keys and the line has room for the hint, keeps the
// moved card selected and reloads.
func (m *Model) acceptMove(msg moveDone) tea.Cmd {
	m.movePending = false
	if msg.card.owner != m.selection.owner {
		return nil
	}
	if msg.err != nil {
		m.say(m.tint("✕ "+actionOutcome(msg.err, ""), toneFailure))
	} else {
		m.say("")
		m.moved = &movedLine{msg.to, msg.card.title}
		// The Overview tab selects a card by task and phase.
		if m.selection.phase == 0 && m.card == msg.card.task && m.cardPhase == msg.from.phase {
			m.cardPhase = msg.to.phase
		}
		if !msg.undo && !m.help && m.menu == nil && !m.searching && len(m.details) == 0 {
			back := boardMove{card: msg.card, from: msg.to, to: msg.from, summary: undoSummary, undo: true}
			back.card.revision = msg.revision
			m.undo = &back
		}
		m.fitMoved()
	}
	// A reload already in flight may have read the board before the move:
	// another one follows it.
	m.push.dirty = m.push.dirty || m.inFlight
	cmd := m.load()
	if len(m.details) != 0 {
		cmd = tea.Batch(cmd, m.refreshDetail())
	}
	return cmd
}

// moveKeys is the Keys row while the picker is open.
func (m *Model) moveKeys() string {
	if m.move.editing {
		return m.keyHints("⏎", "move", "esc", "back")
	}
	return m.keyHints("⏎", "move", "esc", "cancel", "?", "all keys")
}

// moveLines draws the open picker within space rows: under its heading on
// the board, and in the decision box in an open task.
func (m *Model) moveLines(space int) []string {
	p := m.move
	if !p.boxed {
		heading := paint("Move "+ansi.Truncate(p.card.title, 60, "…"), sgrBold) + m.tint(" "+shortID(p.card.task), toneDim)
		return append([]string{heading}, m.moveRows(p, m.width, 3, space-1)...)
	}
	outer := max(12, min(confirmationWidth, m.width))
	inner := outer - 4
	title := ansi.Truncate("Move card", outer-6, "…")
	lines := []string{"┌─ " + paint(title, sgrBold) + " " + strings.Repeat("─", outer-5-ansi.StringWidth(title)) + "┐"}
	rows := []string{p.card.title, m.tint(fmt.Sprintf("%s · rev %d", shortID(p.card.task), p.card.revision), toneDim)}
	for _, row := range append(rows, m.moveRows(p, inner, 2, space-4)...) {
		row = ansi.Truncate(row, inner, "…")
		lines = append(lines, "│ "+row+strings.Repeat(" ", inner-ansi.StringWidth(row))+" │")
	}
	return append(lines, "└"+strings.Repeat("─", outer-2)+"┘")
}

// moveRows are the picker's rows at a width: the phases, gap cells apart,
// the statuses of the chosen phase, the note, the move and what autopilot
// does with it, and the keys. The status list scrolls to keep the chosen
// status visible when space is short.
func (m *Model) moveRows(p *movePicker, width, gap, space int) []string {
	rows := []string{m.movePhases(p, width-stripLabel-1, gap)}
	statuses := p.statuses()
	visible := clamp(space-6, 1, len(statuses))
	start := max(0, p.status-visible+1)
	for i := start; i < start+visible; i++ {
		label := ""
		if i == start {
			label = "Status"
		}
		rows = append(rows, m.stripRow(label, m.moveStatus(p, i, statuses[i])))
	}
	room := width - stripLabel
	keys := m.keyHints("⏎", "move with this note", "esc", "back to the picker")
	note := m.tint("none", toneDim) + "   " + m.keyHints("n", "adds one")
	switch text := strings.TrimSpace(p.note); {
	case p.editing:
		// The end of a long note stays visible beside the cursor.
		text = p.note
		if over := ansi.StringWidth(text) - (room - 3); over > 0 {
			text = ansi.TruncateLeft(text, over+1, "…")
		}
		note = "> " + text + paint(" ", sgrReverse)
	case text != "":
		note = ansi.Truncate(text, room, "…")
	}
	if !p.editing {
		digits := "1"
		if len(statuses) > 1 {
			digits = fmt.Sprintf("1–%d", min(len(statuses), 9))
		}
		keys = m.keyHints("⏎", "move", "← →", "phase", "↑ ↓ "+digits, "status", "n", "note", "esc", "cancel")
	}
	from, to := p.from(), p.to()
	change := m.tint(from.text()+" · pick another phase or status", toneDim)
	if from != to {
		change = m.tint(from.text()+"  →  ", toneDim) + paint(to.text(), sgrBold)
	}
	return append(rows, m.stripRow("Note", note), "", change, m.tint(p.autopilot(), toneDim), keys)
}

// moveStatus is one row of the status list: the accent › on the chosen
// row, the digit that chooses it, the board's glyph and the name, bold when
// chosen. The card's current status is marked on its own phase.
func (m *Model) moveStatus(p *movePicker, index int, status tracking.Status) string {
	label := labelForStatus(status).styled(p.phases[p.phase].StatusStyles[string(status)])
	mark, number, name, tone := "  ", "    ", safe(label.name), toneDim
	if index == p.status {
		mark, name, tone = m.tint("›", toneAccent)+" ", paint(name, sgrBold), toneAccent
	}
	if index < 9 {
		number = m.tint(fmt.Sprintf("[%d]", index+1), tone, sgrBold) + " "
	}
	glyph := label.glyph
	if label.tone != nil {
		glyph = m.tint(glyph, *label.tone)
	}
	row := mark + number + glyph + " " + name
	if p.phase == p.own && status == p.card.status {
		row += m.tint(" · now", toneDim)
	}
	return row
}

// span is a piece of the phase row: its text and how it is painted.
type span struct {
	text  string
	codes []sgr
}

// movePhases is the phase row within room cells: the flow's phases in
// order, gap cells apart, each in its phase tone, the card's own phase
// followed by a dim now and the chosen phase on the key block, which takes
// one cell of the space on each side. A row wider than room scrolls to keep
// the chosen phase visible, with a dim ‹ or › where phases are hidden.
func (m *Model) movePhases(p *movePicker, room, gap int) string {
	names, widths := make([]string, len(p.phases)), make([]int, len(p.phases))
	for i, phase := range p.phases {
		names[i] = phaseName(tracking.Phase(phase.Name))
		widths[i] = ansi.StringWidth(names[i])
		if i == p.own {
			widths[i] += len(" now")
		}
	}
	// fits reports whether phases from..to fit with the marks of the
	// hidden ones.
	fits := func(from, to int) bool {
		w := gap * (to - from)
		for _, width := range widths[from : to+1] {
			w += width
		}
		if from > 0 {
			w += 1 + gap
		}
		if to < len(names)-1 {
			w += gap + 1
		}
		return w <= room
	}
	start := 0
	for start < p.phase && !fits(start, p.phase) {
		start++
	}
	end := p.phase
	for end < len(names)-1 && fits(start, end+1) {
		end++
	}
	dim, space := m.style(toneDim), strings.Repeat(" ", gap)
	spans := []span{{"Phase", dim}, {text: strings.Repeat(" ", stripLabel-len("Phase"))}}
	if start > 0 {
		spans = append(spans, span{"‹", dim}, span{text: space})
	}
	chosen := 0
	for i := start; i <= end; i++ {
		if i > start {
			spans = append(spans, span{text: space})
		}
		codes := m.style(phaseTone(tracking.Phase(p.phases[i].Name)))
		if p.gone && i == p.own {
			codes = dim
		}
		if i == p.phase {
			chosen = len(spans)
		}
		spans = append(spans, span{names[i], codes})
		if i == p.own {
			spans = append(spans, span{" now", dim})
		}
	}
	if end < len(names)-1 {
		spans = append(spans, span{text: space}, span{"›", dim})
	}
	// The chosen phase's block takes a cell of the space before it and of
	// the space or the now mark after it.
	spans[chosen].text, spans[chosen].codes = " "+spans[chosen].text+" ", m.keyCodes()
	if p.gone && p.phase == p.own {
		spans[chosen].codes = []sgr{sgrReverse, sgrFaint}
	}
	spans[chosen-1].text = spans[chosen-1].text[1:]
	if chosen+1 < len(spans) {
		spans[chosen+1].text = spans[chosen+1].text[1:]
	}
	var row strings.Builder
	for _, s := range spans {
		row.WriteString(paint(s.text, s.codes...))
	}
	return row.String()
}
