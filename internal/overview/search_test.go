package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// phaseReader serves one fixture page per phase and records every request.
// The Overview tab reads the phases concurrently.
type phaseReader struct {
	mu       sync.Mutex
	requests []tracking.OverviewRequest
	fail     tracking.Phase
	cards    map[tracking.Phase][]tracking.OverviewCard
}

func (r *phaseReader) Overview(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, q)
	if q.Phase == r.fail {
		return tracking.OverviewSnapshot{}, errors.New("phase read failed")
	}
	counts := map[tracking.Phase]int{}
	for _, phase := range phases {
		counts[phase] = len(r.cards[phase])
	}
	return tracking.OverviewSnapshot{OverviewRequest: q, Name: "Fixture project", At: boardAt, PhaseCounts: counts,
		Cards: slices.Clone(r.cards[q.Phase])}, nil
}

func (r *phaseReader) ListProjects(context.Context, tracking.PageRequest) (tracking.Page[tracking.Project], error) {
	return tracking.Page[tracking.Project]{Items: []tracking.Project{{ID: owner, Name: "Fixture project"}}}, nil
}

// taken returns and clears the recorded requests, sorted by phase order.
func (r *phaseReader) taken() []tracking.OverviewRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	requests := r.requests
	r.requests = nil
	slices.SortFunc(requests, func(a, b tracking.OverviewRequest) int {
		return slices.Index(phases, a.Phase) - slices.Index(phases, b.Phase)
	})
	return requests
}

// newPhaseReader has one card in every phase. The delivered task has both a
// Ship and a TAD card with the same task ID.
func newPhaseReader() *phaseReader {
	return &phaseReader{cards: map[tracking.Phase][]tracking.OverviewCard{
		tracking.PhaseBacklog: {{TaskID: "task-b1", Revision: 1, Title: "Draft login page", Status: tracking.StatusQueued}},
		tracking.PhaseShaping: {{TaskID: "task-s1", Revision: 2, Title: "Shape billing export", Status: tracking.StatusWaitingForUser}},
		tracking.PhaseBuild:   {{TaskID: "task-u1", Revision: 1, Title: "Build login API", Status: tracking.StatusRunning, Attention: true}},
		tracking.PhaseQA:      {{TaskID: "task-a1", Revision: 1, Title: "Verify billing totals", Status: tracking.StatusFailed}},
		tracking.PhaseShip:    {{TaskID: "task-d1", Revision: 3, Title: "Deliver search", Status: tracking.StatusComplete, Summary: "Delivered"}},
		tracking.PhaseTAD:     {{TaskID: "task-d1", Revision: 3, Title: "Deliver search", Status: tracking.StatusQueued, Summary: "Monitoring"}},
	}}
}

// overviewRow is one Overview card row at the 120-cell reference width: the
// phase sits before the right-aligned short task ID.
func overviewRow(gutter, title, phase, id string) string {
	return listed(gutter, title, fmt.Sprintf("%-7s  %s", phase, id))
}

func typeText(t *testing.T, m *Model, text string) {
	t.Helper()
	for _, r := range text {
		if _, cmd := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)}); cmd != nil {
			t.Fatalf("typing %q produced a command", r)
		}
	}
}

func shiftF(m *Model) {
	_, _ = m.Update(tea.KeyPressMsg{Code: 'f', ShiftedCode: 'F', Mod: tea.ModShift, Text: "F"})
}

func selection(m *Model) string {
	return string(m.card) + "/" + string(m.cardPhase)
}

func TestOverviewTabListsEveryPhase(t *testing.T) {
	r := newPhaseReader()
	m := New(t.Context(), r, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	m.saved.flow = tracking.FlowView{ProjectID: owner, Definition: flow.Default()}

	// The board opens on the Overview tab, which reads the same page of
	// every phase.
	requests := r.taken()
	equal(t, len(requests), len(phases))
	for i, q := range requests {
		equal(t, q, tracking.OverviewRequest{ProjectID: owner, Phase: phases[i]})
	}
	styled, plain := screen(t, m)
	equal(t, plain[1], " Overview 6   Backlog 1   Shaping 1   Build 1   QA 1   Ship 1   TAD 1 ")
	contains(t, styled[1], paint(" Overview 6 ", sgrReverse, sgrBold))
	contains(t, styled[1], paint(" Backlog 1 ", sgrFaint))

	// Every phase's cards share the status sections, each row naming its phase.
	want := []string{
		heading("◆ Waiting for user 1"),
		selectedRow(overviewRow("  ", "Shape billing export", "Shaping", "task-s1")),
		heading("✕ Failed 1"),
		overviewRow("  ", "Verify billing totals", "QA", "task-a1"),
		heading("◐ Running 1"),
		overviewRow("! ", "Build login API", "Build", "task-u1"),
		heading("○ Queued 2"),
		overviewRow("  ", "Draft login page", "Backlog", "task-b1"),
		overviewRow("  ", "Deliver search", "TAD", "task-d1"),
		heading("✓ Complete 1"),
		overviewRow("  ", "Deliver search", "Ship", "task-d1"),
	}
	for i, line := range want {
		equal(t, plain[4+i], line)
	}
	// The selected row, phase word included, is on the band; other rows
	// pad the phase word to seven cells in its phase tone, which in ANSI-16
	// is faint for Backlog and the terminal's foreground otherwise, before
	// the dim short ID.
	equal(t, styled[5], banded(overviewRow("  ", "Shape billing export", "Shaping", "task-s1")))
	equal(t, styled[7], strings.TrimSuffix(overviewRow("  ", "Verify billing totals", "QA", "task-a1"), "task-a1")+paint("task-a1", sgrFaint))
	equal(t, styled[11], "    Draft login page"+strings.Repeat(" ", 120-20-16)+paint("Backlog", sgrFaint)+"  "+paint("task-b1", sgrFaint))
	equal(t, plain[21], "Task      task-s1 · Shaping · Waiting for user · rev 2")
	equal(t, plain[22], "Run        s  shipit-shape in Claude   c custom prompt   h switch to Codex")
	equal(t, plain[23], boardKeys("open"))

	// The Ship and TAD cards of one task are selected separately.
	for _, want := range []string{"task-a1/qa", "task-u1/build", "task-b1/backlog", "task-d1/tad", "task-d1/ship"} {
		key(m, tea.KeyDown, 0)
		equal(t, selection(m), want)
		if want == "task-d1/tad" {
			_, plain = screen(t, m)
			equal(t, plain[21], "Task      task-d1 · TAD · Queued · rev 3   Monitoring")
		}
	}
	apply(m, key(m, 'r', 0))
	equal(t, selection(m), "task-d1/ship")
	_, plain = screen(t, m)
	equal(t, plain[21], "Task      task-d1 · Ship · Complete · rev 3   Delivered")

	// A long title leaves room for the phase and ID.
	r.cards[tracking.PhaseQA][0].Title = strings.Repeat("Long title ", 20)
	apply(m, key(m, 'r', 0))
	_, plain = screen(t, m)
	equal(t, plain[7], overviewRow("  ", ansi.Truncate(strings.Repeat("Long title ", 20), 97, "…"), "QA", "task-a1"))

	// Any failed phase fails the read; the last whole board stays visible.
	r.fail = tracking.PhaseQA
	apply(m, key(m, 'r', 0))
	_, plain = screen(t, m)
	contains(t, plain[0], "✕ snapshot unavailable · stale since 15:04:05Z")
	equal(t, plain[14], selectedRow(overviewRow("  ", "Deliver search", "Ship", "task-d1")))
	r.fail = ""
	r.taken()

	// Tab moves to Backlog, which reads only its phase; Shift-Tab returns to
	// the Overview and then wraps to TAD.
	apply(m, key(m, tea.KeyTab, 0))
	equal(t, len(r.taken()), 1)
	_, plain = screen(t, m)
	contains(t, plain[1], " Backlog 1 ")
	equal(t, plain[4], heading("○ Queued 1"))
	equal(t, plain[5], selectedRow(listed("  ", "Draft login page", "task-b1")))
	equal(t, plain[21], "Task      task-b1 · Backlog · Queued · rev 1")
	apply(m, key(m, tea.KeyTab, tea.ModShift))
	equal(t, m.selection.phase, 0)
	equal(t, len(r.taken()), len(phases))
	apply(m, key(m, tea.KeyTab, tea.ModShift))
	equal(t, m.selection.phase, len(phases))
	requests = r.taken()
	equal(t, len(requests), 1)
	equal(t, requests[0].Phase, tracking.PhaseTAD)
	equal(t, selection(m), "task-d1/tad")
}

// Shift is Shipit's only command modifier: Ctrl-F no longer searches, and
// Shift+F arrives either as its text or as the shift chord.
func TestSearchOpensWithShiftNotControl(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	key(m, 'f', tea.ModCtrl)
	equal(t, m.searching, false)
	key(m, 'f', tea.ModShift)
	equal(t, m.searching, true)
}

func TestBoardSearchFiltersThePhaseTab(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	shiftF(m)
	equal(t, m.searching, true)
	styled, plain := screen(t, m)
	equal(t, plain[2], "/    6 of 6 in Ship   ⏎ keep  Esc clear")
	contains(t, styled[2], paint("/", sgrBold, sgrCyan)+" "+paint(" ", sgrReverse))
	equal(t, plain[3], "7d Phase exits 4   Queued 4   ! gaps   m metrics")

	// Matching ignores case and filters live; the selection moves to the
	// first match when the selected card stops matching.
	typeText(t, m, "RUN")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ RUN   2 of 6 in Ship   ⏎ keep  Esc clear")
	equal(t, plain[5], heading("◐ Running 2"))
	equal(t, plain[6], selectedRow(listed("! ", "Run one", "task-r1")))
	equal(t, plain[7], listed("  ", "Run two", "task-r2"))
	equal(t, plain[8], "")
	equal(t, m.card, "task-r1")

	// Shortcut letters and ? are text while the input has focus.
	typeText(t, m, "qpim?")
	equal(t, m.help, false)
	equal(t, m.metricsOpen, false)
	equal(t, m.selection.owner, owner)
	equal(t, len(m.details), 0)
	equal(t, m.query, "RUNqpim?")
	styled, plain = screen(t, m)
	equal(t, plain[2], "/ RUNqpim?   0 of 6 in Ship · Overview searches every phase   ⏎ keep  Esc clear")
	equal(t, plain[5], "no cards match “RUNqpim?”")
	equal(t, styled[5], paint("no cards match “RUNqpim?”", sgrFaint))
	equal(t, plain[21], "Task      No card selected")
	equal(t, m.card, "")
	for range 5 {
		key(m, tea.KeyBackspace, 0)
	}
	equal(t, m.query, "RUN")
	equal(t, m.card, "task-r1")

	// Up and Down move through the matches while typing.
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "task-r2")
	equal(t, m.searching, true)

	// Enter keeps the filter and returns the keys to the board.
	key(m, tea.KeyEnter, 0)
	equal(t, m.searching, false)
	_, plain = screen(t, m)
	equal(t, plain[2], "/ RUN  2 of 6 in Ship   ⇧F edit  Esc clear")
	equal(t, m.card, "task-r2")
	key(m, tea.KeyUp, 0)
	equal(t, m.card, "task-r1")
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "task-r1")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "task-r2")

	// Shift+F reopens the current query; Ctrl-U empties it.
	shiftF(m)
	equal(t, m.query, "RUN")
	key(m, 'u', tea.ModCtrl)
	equal(t, m.query, "")
	equal(t, m.card, "task-r2")
	typeText(t, m, "external pr")
	equal(t, m.card, "task-q1")
	key(m, tea.KeyEnter, 0)

	// A refresh keeps the filter and the matching selection.
	apply(m, key(m, 'r', 0))
	equal(t, m.query, "external pr")
	equal(t, m.card, "task-q1")

	// Esc clears the search and restores the list; it never leaves the board.
	key(m, tea.KeyEscape, 0)
	equal(t, m.query, "")
	equal(t, m.selection.owner, owner)
	equal(t, m.card, "task-q1")
	_, plain = screen(t, m)
	equal(t, plain[2], "7d Phase exits 4   Queued 4   ! gaps   m metrics")
	equal(t, plain[4], heading("◆ Waiting for user 1"))

	// Esc while typing also clears the query.
	shiftF(m)
	typeText(t, m, "zz")
	key(m, tea.KeyEscape, 0)
	equal(t, m.query, "")
	equal(t, m.searching, false)
	equal(t, m.card, "task-w1")
	key(m, tea.KeyEscape, 0)
	equal(t, m.selection.owner, owner)
	key(m, 'p', 0)
	equal(t, m.selection.owner, project.ID(""))
}

func TestSearchScopeFollowsTheTab(t *testing.T) {
	r := newPhaseReader()
	m := New(t.Context(), r, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())

	// The Overview searches every phase's cards.
	shiftF(m)
	typeText(t, m, "login")
	_, plain := screen(t, m)
	equal(t, plain[2], "/ login   2 of 6 in Overview   ⏎ keep  Esc clear")
	equal(t, plain[5], heading("◐ Running 1"))
	equal(t, plain[6], selectedRow(overviewRow("! ", "Build login API", "Build", "task-u1")))
	equal(t, plain[7], heading("○ Queued 1"))
	equal(t, plain[8], overviewRow("  ", "Draft login page", "Backlog", "task-b1"))
	equal(t, selection(m), "task-u1/build")

	// The phase shown on Overview rows is searchable there.
	key(m, 'u', tea.ModCtrl)
	typeText(t, m, "ship")
	_, plain = screen(t, m)
	equal(t, plain[2], "/ ship   1 of 6 in Overview   ⏎ keep  Esc clear")
	equal(t, selection(m), "task-d1/ship")
	key(m, 'u', tea.ModCtrl)
	typeText(t, m, "login")

	// Tab keeps the query and applies it to the next tab's cards.
	cmd := key(m, tea.KeyTab, 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "/ login    ⏎ keep  Esc clear")
	apply(m, cmd)
	equal(t, m.searching, true)
	_, plain = screen(t, m)
	equal(t, plain[2], "/ login   1 of 1 in Backlog   ⏎ keep  Esc clear")
	equal(t, plain[6], selectedRow(listed("  ", "Draft login page", "task-b1")))
	equal(t, selection(m), "task-b1/backlog")
	key(m, tea.KeyEnter, 0)
	apply(m, key(m, tea.KeyTab, 0))
	_, plain = screen(t, m)
	equal(t, plain[2], "/ login  0 of 1 in Shaping · 2 in Overview   ⇧F edit  Esc clear")
	equal(t, plain[5], "no cards match “login”")
	equal(t, m.card, "")

	// Phase names are not matched on a phase tab, where rows do not show them.
	shiftF(m)
	key(m, 'u', tea.ModCtrl)
	typeText(t, m, "shaping")
	equal(t, m.card, "")
	key(m, 'u', tea.ModCtrl)
	equal(t, selection(m), "task-s1/shaping")

	// Choosing another project clears the search.
	typeText(t, m, "billing")
	key(m, tea.KeyEnter, 0)
	apply(m, key(m, 'p', 0))
	equal(t, m.query, "")
	equal(t, m.searching, false)
	apply(m, key(m, tea.KeyEnter, 0))
	equal(t, m.selection, location{owner: owner})
	equal(t, m.query, "")
}

func TestSearchedCardOpensDetails(t *testing.T) {
	const id tracking.TaskID = "second"
	reader := interactionReader{task: func(_ context.Context, _ project.ID, taskID tracking.TaskID) (tracking.Task, error) {
		if taskID != id {
			t.Fatalf("opened wrong task %s", taskID)
		}
		return tracking.Task{ProjectID: owner, ID: id, Title: "Second", Revision: 1, Phase: tracking.PhaseBacklog,
			Status: tracking.StatusQueued}, nil
	}}
	m := New(t.Context(), reader, owner, false)
	m.selection.phase = 1
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: []tracking.OverviewCard{
		{TaskID: "first", Status: tracking.StatusQueued, Title: "First"},
		{TaskID: id, Status: tracking.StatusQueued, Title: "Second"},
	}}})
	shiftF(m)
	typeText(t, m, "sec")
	key(m, tea.KeyEnter, 0)
	if key(m, tea.KeyEnter, 0) == nil || len(m.details) != 1 || m.details[0].task != id {
		t.Fatalf("Enter did not open the matching card: %+v", m.details)
	}
}

// Collapsed statuses work on the Overview tab, where one task can have a
// card in two phases, and keep their header selected while searching.
func TestOverviewTabCollapsesStatusesWhileSearching(t *testing.T) {
	r := newPhaseReader()
	m := New(t.Context(), r, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	for range 3 {
		key(m, tea.KeyDown, 0)
	}
	equal(t, selection(m), "task-b1/backlog")
	key(m, tea.KeySpace, 0)
	equal(t, selection(m), "/")
	equal(t, m.heading, tracking.StatusQueued)
	_, plain := screen(t, m)
	equal(t, plain[10], heading("○ Queued 2 ▸"))
	equal(t, plain[11], heading("✓ Complete 1"))
	equal(t, plain[21], "Task      Queued · 2 collapsed")
	equal(t, plain[22], "")
	// The phase of the next card is restored with its task ID.
	key(m, tea.KeyDown, 0)
	equal(t, selection(m), "task-d1/ship")
	key(m, tea.KeyUp, 0)
	equal(t, m.heading, tracking.StatusQueued)

	// A query that still matches the collapsed status keeps its header
	// selected; the header counts only the matches.
	shiftF(m)
	typeText(t, m, "deliver")
	equal(t, m.heading, tracking.StatusQueued)
	_, plain = screen(t, m)
	contains(t, strings.Join(plain, "\n"), heading("○ Queued 1 ▸"))
	// A query without matches in it selects the first matching row.
	key(m, tea.KeyBackspace, 0)
	for range 6 {
		key(m, tea.KeyBackspace, 0)
	}
	typeText(t, m, "verify")
	equal(t, m.heading, "")
	equal(t, selection(m), "task-a1/qa")
	// No match leaves nothing selected.
	typeText(t, m, "zzz")
	equal(t, selection(m), "/")
	equal(t, m.heading, "")
	key(m, tea.KeyEnter, 0)
	// Space expands the collapsed status on the cleared board.
	key(m, tea.KeyEscape, 0)
	for range 4 {
		key(m, tea.KeyDown, 0)
	}
	equal(t, m.heading, tracking.StatusQueued)
	key(m, tea.KeySpace, 0)
	equal(t, selection(m), "task-b1/backlog")
}

// pushPhaseReader is a phase reader whose daemon has the change wait.
type pushPhaseReader struct {
	*phaseReader
	*waiter
}

// Task 83 correction: the Overview count of a phase tab's search follows
// the page the user last loaded. A reload that follows a change, by the
// daemon's wait or by r, drops the cached Overview page on a phase tab,
// and the bar says that Overview searches every phase until the Overview
// tab loads again. The 5-second tick keeps the page: it refreshes figures.
func TestSearchNoteDropsTheOverviewPageOnAChangeReload(t *testing.T) {
	m := New(t.Context(), pushPhaseReader{newPhaseReader(), &waiter{}}, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	// A tab change opens a wait beside its load; settle leaves the wait held.
	run := func(cmd tea.Cmd) { feed(m, settle(cmd)) }
	run(m.load())
	shiftF(m)
	typeText(t, m, "login")
	key(m, tea.KeyEnter, 0)
	run(key(m, tea.KeyTab, 0))
	run(key(m, tea.KeyTab, 0))
	bar := func() string {
		t.Helper()
		_, plain := screen(t, m)
		return plain[2]
	}
	counted := "/ login  0 of 1 in Shaping · 2 in Overview   ⇧F edit  Esc clear"
	dropped := "/ login  0 of 1 in Shaping · Overview searches every phase   ⇧F edit  Esc clear"
	equal(t, bar(), counted)

	// The periodic refresh of the phase tab keeps the count.
	_, cmd := m.Update(refreshTick{})
	run(cmd)
	equal(t, bar(), counted)

	// r on the phase tab drops it.
	run(key(m, 'r', 0))
	equal(t, bar(), dropped)

	// Opening Overview again restores the count.
	run(key(m, tea.KeyTab, tea.ModShift))
	run(key(m, tea.KeyTab, tea.ModShift))
	equal(t, m.selection.phase, 0)
	run(key(m, tea.KeyTab, 0))
	run(key(m, tea.KeyTab, 0))
	equal(t, bar(), counted)

	// A reload queued by the daemon's change wait drops it too.
	deliver(m, tracking.ChangeMark{Watermark: 1}, nil)
	equal(t, bar(), counted)
	run(deliver(m, tracking.ChangeMark{Watermark: 2, Changed: true}, nil))
	equal(t, m.push.dirty, false)
	equal(t, bar(), dropped)

	// A change reload on the Overview tab itself loads the page.
	run(key(m, tea.KeyTab, tea.ModShift))
	run(key(m, tea.KeyTab, tea.ModShift))
	run(deliver(m, tracking.ChangeMark{Watermark: 3, Changed: true}, nil))
	run(key(m, tea.KeyTab, 0))
	run(key(m, tea.KeyTab, 0))
	equal(t, bar(), counted)
}
