package overview

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

type batchReview struct {
	names         []string
	index, offset int
	requests      []Dispatch
	profile       string
	lines         []string
	running       bool
}

type batchDone []string

// SetBatchLauncher supplies the background launch operation. It returns one
// outcome per reviewed request, in review order.
func (m *Model) SetBatchLauncher(launch func(context.Context, []Dispatch) []string) {
	m.launchBatch = launch
}

func (m *Model) visibleRangeCards() []boardCard {
	var cards []boardCard
	for _, group := range m.sections() {
		if !m.collapsed[group.status] {
			cards = append(cards, group.cards...)
		}
	}
	return cards
}

func (m *Model) clearRange() {
	m.cardRange, m.rangeAnchor = nil, ""
	if m.batch != nil && !m.batch.running && m.batch.lines == nil {
		m.batch = nil
	}
}

func (m *Model) shiftRange(key string) {
	if m.selection.phase == 0 || !m.hasData || m.loadErr != nil || m.card == "" {
		return
	}
	cards := m.visibleRangeCards()
	focus := slices.IndexFunc(cards, m.selected)
	step := 1
	if key == "shift+up" {
		step = -1
	}
	next := focus + step
	if focus < 0 || next < 0 || next >= len(cards) {
		return
	}
	if m.rangeAnchor == "" {
		m.rangeAnchor = m.card
	}
	anchor := slices.IndexFunc(cards, func(c boardCard) bool { return c.TaskID == m.rangeAnchor })
	m.cardRange = slices.Clone(cards[min(anchor, next) : max(anchor, next)+1])
	m.choose(cards[next])
}

// checkRange keeps the range while every one of its cards is still
// visible, at the same revision and phase and in the same relative order;
// a card another refresh moved between them does not clear it. A range
// card that changed, left the page or changed phase clears the range and
// ends an open review.
func (m *Model) checkRange() {
	if len(m.cardRange) == 0 {
		return
	}
	kept := 0
	for _, card := range m.visibleRangeCards() {
		if kept < len(m.cardRange) && sameCard(card, m.cardRange[kept]) {
			kept++
		}
	}
	if kept < len(m.cardRange) {
		if m.batch != nil && !m.batch.running {
			m.batch.lines = []string{"Selection changed. No sessions started."}
			m.batch.offset, m.batch.requests = 0, nil
		}
		m.clearRange()
	}
}

// sameCard reports the same task at the same revision and phase.
func sameCard(a, b boardCard) bool {
	return a.TaskID == b.TaskID && a.Revision == b.Revision && a.phase == b.phase
}

func (m *Model) openBatch() {
	if m.sessions == nil || m.launchBatch == nil {
		m.say("Batch dispatch needs tmux 3 or later on PATH. Install tmux and reopen Shipit.")
		return
	}
	names := phaseChoices(m.saved.flow, m.cardPhase)
	if len(names) == 0 {
		m.say("This phase has no skill to dispatch.")
		return
	}
	m.batch = &batchReview{names: names}
	if len(names) == 1 {
		m.reviewBatch()
	}
}

func (m *Model) reviewBatch() {
	b := m.batch
	h := m.harnessFor(m.saved.flow, m.cardPhase)
	dir, blocked := m.dispatchTarget(m.selection.owner, h)
	if blocked != "" {
		b.lines = []string{blocked}
		return
	}
	d := &detailState{flow: m.saved.flow}
	request := Dispatch{ProjectID: m.selection.owner, Harness: h, Phase: m.cardPhase, Dir: dir, Skill: b.names[b.index]}
	if !m.prepareSkill(d, &request) {
		b.lines = []string{d.output}
		return
	}
	b.profile = m.launchProfile(request.ProjectID, request.Harness, request.Phase)
	for _, card := range m.cardRange {
		request.TaskID, request.Revision, request.Title = card.TaskID, card.Revision, card.Title
		request.Token = harness.NewSessionID()
		prompt, err := m.dispatchPrompt(request, tracking.Task{ID: card.TaskID, Phase: card.phase, Revision: card.Revision, Title: card.Title}, "")
		if err != nil {
			b.lines = []string{"Cannot send this skill inline. Run shipit skills sync and review again."}
			b.requests = nil
			return
		}
		request.Prompt = prompt
		b.requests = append(b.requests, request)
	}
}

func (m *Model) batchKey(key string) tea.Cmd {
	b := m.batch
	if b.running {
		return nil
	}
	if key == "esc" {
		m.batch = nil
		return nil
	}
	if m.terminalTooSmall() {
		return nil
	}
	if b.lines != nil || b.requests != nil {
		switch key {
		case "up", "pgup":
			rows, _ := m.batchBody()
			b.offset = max(0, min(b.offset, len(rows)-(m.height-1))-1)
		case "down", "pgdown":
			rows, _ := m.batchBody()
			b.offset = min(b.offset+1, max(0, len(rows)-(m.height-1)))
		case "enter":
			if b.lines == nil {
				b.running = true
				requests := slices.Clone(b.requests)
				launch, ctx := m.launchBatch, m.ctx
				return func() tea.Msg { return batchDone(launch(ctx, requests)) }
			}
		}
		return nil
	}
	switch key {
	case "up", "down":
		b.index = move(b.index, len(b.names), key)
	case "enter":
		m.reviewBatch()
	}
	return nil
}

func (m *Model) batchLines(space int) []string {
	rows, footer := m.batchBody()
	if m.batch.running {
		return rows
	}
	available := max(0, space-1)
	offset := min(m.batch.offset, max(0, len(rows)-available))
	if m.batch.requests == nil && m.batch.lines == nil {
		offset = max(0, m.batch.index-available+2)
	}
	end := min(len(rows), offset+available)
	return append(rows[offset:end:end], footer)
}

func (m *Model) batchBody() ([]string, string) {
	b := m.batch
	switch {
	case b.running:
		return []string{"Starting reviewed background sessions…"}, ""
	case b.lines != nil:
		return m.wrapBatchRows(append([]string{"Batch dispatch results"}, b.lines...)), "↑↓ scroll · Esc close"
	case b.requests != nil:
		r := b.requests[0]
		mode := "installed"
		if r.Inline {
			mode = "sent inline"
		}
		rows := []string{
			fmt.Sprintf("Review %d cards · %s · %s · %s (%s)", len(b.requests), phaseName(r.Phase), r.Harness.Name(), r.Skill, mode),
			"Directory " + r.Dir,
		}
		if b.profile != "" {
			rows = append(rows, b.profile)
		}
		for _, r := range b.requests {
			rows = append(rows, fmt.Sprintf("%s · revision %d · %s", r.TaskID, r.Revision, r.Title))
		}
		return m.wrapBatchRows(rows), "↑↓ Enter start · Esc"
	default:
		rows := []string{"Choose a phase skill"}
		for i, name := range b.names {
			rows = append(rows, boardMarker(i == b.index)+safe(name))
		}
		return rows, "↑↓ Enter review · Esc"
	}
}

func (m *Model) wrapBatchRows(rows []string) []string {
	var lines []string
	for _, row := range rows {
		lines = append(lines, strings.Split(ansi.Hardwrap(safeLimit(row, len(row)), m.width, true), "\n")...)
	}
	return lines
}
