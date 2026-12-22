package overview

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseStatusBoardOrderAndMoveHelp(t *testing.T) {
	m := New(t.Context(), nil, "", false)
	m.saved.board.FlowPhases = []string{"build", "qa"}
	m.saved.board.PhaseStatuses = map[string][]string{
		"build": {"queued", "review-other", "em-revisao"},
		"qa":    {"em_revisao", "queued", "review-other"},
	}
	cards := []boardCard{
		{OverviewCard: tracking.OverviewCard{Status: "em_revisao", Title: "Selected"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "review-other", Title: "Ordinary title"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "queued", Title: "Queued for work"}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "historical", Title: "Historical"}, phase: "prior"},
	}
	m.saved.all = cards
	sectionOrder := func(want ...tracking.Status) {
		t.Helper()
		var got []tracking.Status
		for _, section := range m.sections() {
			got = append(got, section.status)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("sections = %v, want %v", got, want)
		}
	}
	sectionOrder("queued", "review-other", "em_revisao", "historical")
	m.query = "REVIEW-OTHER"
	sectionOrder("review-other")
	m.query = ""
	m.selection.phase = 4
	for _, card := range cards[:3] {
		m.saved.board.Cards = append(m.saved.board.Cards, card.OverviewCard)
	}
	sectionOrder("em_revisao", "queued", "review-other")

	move := intent{move: &tracking.CardUpdate{}, moveFlow: flow.Definition{
		Phases: []flow.Phase{{Name: "qa", Statuses: m.saved.board.PhaseStatuses["qa"]}}, Done: "qa",
	}}
	if got := move.moveStatusPrompt("qa"); got != "Status (em_revisao, queued, review-other)" {
		t.Fatalf("status help = %q", got)
	}
	if got := move.moveStatusPrompt("elsewhere"); got != "Status (queued, running, waiting_for_user, blocked, failed, complete)" {
		t.Fatalf("unknown phase help = %q", got)
	}
	got, err := move.withInput([]string{"operator", "qa", "em_revisao", "Awaiting review"})
	if err != nil || got.move.Status != "em_revisao" {
		t.Fatalf("custom move = %+v, %v", got.move, err)
	}
	got, err = move.withInput([]string{"operator", "elsewhere", "queued", "Awaiting assignment"})
	if err != nil || got.move.Status != tracking.StatusQueued {
		t.Fatalf("unknown phase move = %+v, %v", got.move, err)
	}
}

func TestPhaseStatusPinnedCardAndPinnedStatusKeepSeparateSections(t *testing.T) {
	m := New(t.Context(), nil, "", false)
	m.saved.board.FlowPhases = []string{"qa"}
	m.saved.board.PhaseStatuses = map[string][]string{"qa": {"queued", "pinned", "em_revisao"}}
	m.saved.all = []boardCard{
		{OverviewCard: tracking.OverviewCard{Status: "em_revisao", Title: "Pinned card", Pinned: true}, phase: "qa"},
		{OverviewCard: tracking.OverviewCard{Status: "pinned", Title: "Ordinary card"}, phase: "qa"},
	}
	sections := m.sections()
	if len(sections) != 2 || len(sections[0].cards) != 1 || len(sections[1].cards) != 1 ||
		sections[0].cards[0].Title != "Pinned card" || sections[1].cards[0].Title != "Ordinary card" {
		t.Fatalf("unexpected sections: %+v", sections)
	}
	if got := labelForStatus(sections[0].cards[0].Status); got.name != "em_revisao" {
		t.Fatalf("pinned custom status label = %+v", got)
	}
}

func TestPhaseStatusStylesOnBoardAndTask(t *testing.T) {
	m := New(t.Context(), nil, "", false)
	m.width = 52
	m.SetPalette(PaletteTrueColor)
	const definition = `{"phases":[
		{"name":"build","statuses":["queued","approved_by_peers"]},
		{"name":"qa","statuses":["queued","merge_conflict","approved_by_peers","complete"],"status_styles":{
			"queued":{"icon":"◷"},
			"merge_conflict":{"icon":"⚡","color":"failure"},
			"approved_by_peers":{"icon":"✔","color":"success"},
			"complete":{"color":"warning"}
		}}],"done":"qa"}`
	if err := json.Unmarshal([]byte(definition), &m.saved.flow.Definition); err != nil {
		t.Fatal(err)
	}
	if err := m.saved.flow.Definition.Validate(); err != nil {
		t.Fatal(err)
	}
	m.saved.board.FlowPhases = m.saved.flow.Definition.Names()
	m.saved.board.PhaseStatuses = map[string][]string{"qa": m.saved.flow.Definition.Phases[1].Statuses}
	approved := tracking.OverviewCard{Status: "approved_by_peers", Title: "Approved", TaskID: "task-12345678"}
	conflict := tracking.OverviewCard{Status: "merge_conflict", Title: strings.Repeat("Conflict", 15), Pinned: true, TaskID: "task-23456789"}
	m.saved.all = []boardCard{{approved, "qa"}, {conflict, "qa"}}
	rows := m.boardRows(10)
	contains(t, rows[1], m.tint("⚡", toneFailure)+" Conflict")
	contains(t, ansi.Strip(rows[1]), "…")
	contains(t, rows[2], m.tint("✔", toneSuccess))
	for _, row := range rows {
		if width := ansi.StringWidth(row); width != m.width {
			t.Fatalf("got %d columns, want %d: %q", width, m.width, row)
		}
	}

	// A shared section must not give Build the QA icon.
	other := tracking.OverviewCard{Status: "approved_by_peers", Title: "Build card", TaskID: "task-34567890"}
	m.saved.all = append(m.saved.all, boardCard{other, "build"})
	rows = m.boardRows(10)
	contains(t, ansi.Strip(rows[2]), "○ approved_by_peers 2")
	contains(t, rows[3], m.tint("✔", toneSuccess)+" Approved")
	if strings.Contains(rows[4], "✔") {
		t.Fatalf("QA style leaked into Build: %q", rows[4])
	}

	m.selection.phase = 4
	conflict.Pinned = false
	m.saved.board.Cards = []tracking.OverviewCard{approved, conflict, {Status: "queued"}, {Status: "complete"}}
	rows = m.boardRows(10)
	contains(t, rows[0], m.tint("◷", toneDim))
	contains(t, rows[2], m.tint("⚡", toneFailure))
	contains(t, rows[4], m.tint("✔", toneSuccess))
	contains(t, rows[6], m.tint("✓", toneWarning))
	d := &detailState{flow: m.saved.flow}
	d.data.task = tracking.Task{Phase: "qa", Status: "approved_by_peers"}
	contains(t, d.taskRows(m)[2].body, m.tint("✔", toneSuccess)+" approved_by_peers")
	m.SetPalette(PaletteNoColor)
	if got := d.taskRows(m)[2].body; got != "✔ approved_by_peers" {
		t.Fatalf("NO_COLOR status = %q", got)
	}
	contains(t, m.boardRows(10)[4], "✔ ")
	d.data.task.Phase = "build"
	if got := d.taskRows(m)[2].body; got != "approved_by_peers" {
		t.Fatalf("unstyled status = %q", got)
	}
}
