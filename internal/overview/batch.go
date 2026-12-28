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

func (m *Model) checkRange() {
	if len(m.cardRange) == 0 {
		return
	}
	cards := m.visibleRangeCards()
	start := slices.IndexFunc(cards, func(c boardCard) bool { return c.TaskID == m.cardRange[0].TaskID })
	if start < 0 || len(cards)-start < len(m.cardRange) || !slices.EqualFunc(m.cardRange, cards[start:start+len(m.cardRange)], func(a, b boardCard) bool {
		return a.TaskID == b.TaskID && a.Revision == b.Revision && a.phase == b.phase
	}) {
		if m.batch != nil && !m.batch.running {
			m.batch.lines = []string{"Selection changed. No sessions started."}
			m.batch.offset, m.batch.requests = 0, nil
		}
		m.clearRange()
	}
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
	if b.lines != nil || b.requests != nil {
		switch key {
		case "up", "pgup":
			b.offset = max(0, b.offset-1)
		case "down", "pgdown":
			b.offset = min(b.offset+1, max(len(b.lines), len(b.requests))-1)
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
	b := m.batch
	header, footer := "Choose a phase skill", "↑ ↓ choose · Enter review · Esc cancel"
	var rows []string
	switch {
	case b.running:
		return []string{"Starting reviewed background sessions…"}
	case b.lines != nil:
		header, footer, rows = "Batch dispatch results", "↑ ↓ scroll · Esc close", b.lines
	case b.requests != nil:
		r := b.requests[0]
		mode := "installed"
		if r.Inline {
			mode = "sent inline"
		}
		header = fmt.Sprintf("Review %d cards · %s · %s · %s (%s)", len(b.requests), phaseName(r.Phase), r.Harness.Name(), r.Skill, mode)
		footer = "↑ ↓ scroll · Enter start background sessions · Esc cancel"
		for _, r := range b.requests {
			rows = append(rows, fmt.Sprintf("%s · revision %d · %s", r.TaskID, r.Revision, safe(r.Title)))
		}
		header += "\nDirectory " + safe(r.Dir)
	default:
		for i, name := range b.names {
			rows = append(rows, boardMarker(i == b.index)+safe(name))
		}
	}
	lines := strings.Split(header, "\n")
	lines = append(lines, footer)
	available := max(0, space-len(lines))
	offset := b.offset
	if b.requests == nil && b.lines == nil {
		offset = max(0, b.index-available+1)
	}
	for _, row := range rows[offset:] {
		lines = append(lines, strings.Split(ansi.Wrap(safe(row), max(1, m.width), ""), "\n")...)
		if len(lines) >= space {
			break
		}
	}
	return lines
}
