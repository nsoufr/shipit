package overview

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

var boardAt = time.Date(2026, 12, 9, 15, 4, 5, 0, time.UTC)

func boardSnapshot() tracking.OverviewSnapshot {
	report := &tracking.MetricsReport{MetricsQuery: tracking.MetricsQuery{To: boardAt.Truncate(time.Minute)}, CaughtUp: true,
		MetricsValues: &tracking.MetricsValues{}}
	v := report.MetricsValues
	v.Implementation.Delivered, v.AggregateParents.Delivered, v.ExternalPRReviews.Delivered = 3, 1, 0
	v.Implementation.WIPAtEnd = 4
	v.Deployments.Actual, v.Deployments.ObservedWithoutActual = 2, 1
	v.Monitoring.Covered, v.Monitoring.Due = 3, 4
	v.History.WorkflowGaps = 1
	return tracking.OverviewSnapshot{
		OverviewRequest: tracking.OverviewRequest{ProjectID: owner, Phase: tracking.PhaseShip},
		Name:            "Fixture project", At: boardAt, Metrics: report,
		PhaseCounts: map[tracking.Phase]int{tracking.PhaseBacklog: 1, tracking.PhaseShaping: 0, tracking.PhaseBuild: 0,
			tracking.PhaseQA: 0, tracking.PhaseShip: 6, tracking.PhaseTAD: 0},
		Cards: []tracking.OverviewCard{
			{TaskID: "task-q1", Revision: 3, Title: "Queue one", Status: tracking.StatusQueued, Summary: "Delivered · external PR"},
			{TaskID: "task-r1", Revision: 1, Title: "Run one", Status: tracking.StatusRunning, Attention: true},
			{TaskID: "task-r2", Revision: 1, Title: "Run two", Status: tracking.StatusRunning},
			{TaskID: "task-w1", Revision: 1, Title: "Wait one", Status: tracking.StatusWaitingForUser},
			{TaskID: "task-b1", Revision: 1, Title: "Block one", Status: tracking.StatusBlocked},
			{TaskID: "task-c1", Revision: 1, Title: "Done one", Status: tracking.StatusComplete},
		},
	}
}

// desktopBoard opens a loaded Ship board at the 120x24 reference size.
func desktopBoard(t *testing.T, snapshot tracking.OverviewSnapshot) *Model {
	t.Helper()
	m := New(t.Context(), fakeReader{board: func(context.Context, tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		return snapshot, nil
	}}, owner, false)
	m.selection.phase = 5
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	m.save(loaded{location: m.selection, board: snapshot})
	return m
}

func screen(t *testing.T, m *Model) (styled, plain []string) {
	t.Helper()
	content := m.View().Content
	styled = strings.Split(content, "\n")
	for _, line := range styled {
		plain = append(plain, ansi.Strip(line))
		if w := ansi.StringWidth(line); w > m.width {
			t.Fatalf("line wider than %d: %q", m.width, line)
		}
	}
	if len(styled) > m.height {
		t.Fatalf("%d lines exceed height %d", len(styled), m.height)
	}
	return styled, plain
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// heading is a status section header at the 120-cell reference width:
// glyph, name, page count and a rule to the right edge.
func heading(head string) string {
	return head + " " + strings.Repeat("─", 120-ansi.StringWidth(head)-1)
}

// listed is one card row: the 2-cell selection column, the attention
// gutter, the title and the right-aligned short task ID.
func listed(gutter, title, id string) string {
	left := "  " + gutter + title
	return left + strings.Repeat(" ", 120-ansi.StringWidth(left)-ansi.StringWidth(id)) + id
}

// banded is a selected row at the reference width: the accent ▌ in its
// first cell and the rest of the row on the reversed selection band.
func banded(row string, extra ...sgr) string {
	return paint("▌", append([]sgr{sgrMagenta}, extra...)...) + paint(row[1:], append([]sgr{sgrReverse}, extra...)...)
}

// selectedRow is the plain text of a selected row.
func selectedRow(row string) string {
	return "▌" + row[1:]
}

// stripTask is the strip's Task row: the dim label, the bold short ID and
// the dim phase, status and revision.
func stripTask(id, rest string) string {
	return paint("Task      ", sgrFaint) + paint(id, sgrBold) + paint(rest, sgrFaint)
}

// boardKeys is the strip's Keys row with Enter's label.
func boardKeys(enter string) string {
	return "Keys      ⏎ " + enter + "   ^F search   i inbox   ? all keys   q quit"
}

func TestBoardDesktopLayout(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	styled, plain := screen(t, m)
	equal(t, len(plain), 24)

	// Header: bold title, live status with the snapshot time in UTC.
	equal(t, plain[0], "Shipit  /  Fixture project"+strings.Repeat(" ", 120-26-24)+"● live · as of 15:04:05Z")
	contains(t, styled[0], paint("Shipit  /  Fixture project", sgrBold))
	contains(t, styled[0], paint("●", sgrGreen))

	// Tabs carry whole-project counts; only the active tab is reversed.
	equal(t, plain[1], " Overview 7   Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	contains(t, styled[1], paint(" Ship 6 ", sgrReverse, sgrBold))
	contains(t, styled[1], paint(" Backlog 1 ", sgrFaint))

	// Collapsed metrics keep populations separate and flag gaps, with dim
	// labels and bold figures.
	equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   ! gaps   m quota, throughput, tokens")
	contains(t, styled[2], paint("7d Delivered ", sgrFaint)+paint("3", sgrBold)+paint(" impl · ", sgrFaint)+paint("1", sgrBold)+
		paint(" parent · ", sgrFaint)+paint("0", sgrBold)+paint(" PR", sgrFaint)+"   "+paint("WIP ", sgrFaint)+paint("4", sgrBold))
	contains(t, styled[2], paint("! gaps", sgrYellow))
	contains(t, styled[2], paint("m", sgrBold)+" "+paint("quota, throughput, tokens", sgrFaint))

	// One full-width list: statuses with cards on this page, who has to act
	// first, each under a section header. Failed has no cards and is hidden.
	want := []string{
		heading("◆ Waiting for user 1"),
		selectedRow(listed("  ", "Wait one", "task-w1")),
		heading("■ Blocked 1"),
		listed("  ", "Block one", "task-b1"),
		heading("◐ Running 2"),
		listed("! ", "Run one", "task-r1"),
		listed("  ", "Run two", "task-r2"),
		heading("○ Queued 1"),
		listed("  ", "Queue one", "task-q1"),
		heading("✓ Complete 1"),
		listed("  ", "Done one", "task-c1"),
	}
	for i, line := range want {
		equal(t, plain[4+i], line)
	}
	for _, line := range plain[4+len(want) : 20] {
		equal(t, line, "")
	}
	// The section holding the selection has its name in the accent; glyphs
	// keep their own colour and every label keeps its glyph without colour.
	rule := func(head string) string {
		return paint(" "+strings.Repeat("─", 120-ansi.StringWidth(head)-1), sgrFaint)
	}
	equal(t, styled[4], paint("◆", sgrYellow)+" "+paint("Waiting for user", sgrBold, sgrMagenta)+paint(" 1", sgrFaint)+rule("◆ Waiting for user 1"))
	equal(t, styled[6], paint("■", sgrYellow)+" "+paint("Blocked", sgrBold)+paint(" 1", sgrFaint)+rule("■ Blocked 1"))
	equal(t, styled[8], "◐ "+paint("Running", sgrBold)+paint(" 2", sgrFaint)+rule("◐ Running 2"))
	equal(t, styled[11], paint("○", sgrFaint)+" "+paint("Queued", sgrBold)+paint(" 1", sgrFaint)+rule("○ Queued 1"))
	equal(t, styled[13], paint("✓", sgrGreen)+" "+paint("Complete", sgrBold)+paint(" 1", sgrFaint)+rule("✓ Complete 1"))
	// The selected row has the accent marker and the band across the full
	// width in regular weight.
	equal(t, styled[5], banded(listed("  ", "Wait one", "task-w1")))
	equal(t, styled[9], "  "+paint("!", sgrBold, sgrYellow)+" Run one"+strings.Repeat(" ", 120-11-7)+paint("task-r1", sgrFaint))

	// The strip is pinned to the bottom four rows: a rule, then the
	// labelled Task, Run and Keys rows. Ship has no phase skill, so Run
	// offers the custom prompt and the harness switch.
	equal(t, plain[20], strings.Repeat("─", 120))
	equal(t, styled[20], paint(strings.Repeat("─", 120), sgrFaint))
	equal(t, plain[21], "Task      task-w1 · Ship · Waiting for user · rev 1")
	equal(t, styled[21], stripTask("task-w1", " · Ship · Waiting for user · rev 1"))
	equal(t, plain[22], "Run       c custom prompt   h switch to Codex")
	equal(t, styled[22], paint("Run       ", sgrFaint)+paint("c", sgrBold)+" "+paint("custom prompt", sgrFaint)+"   "+
		paint("h", sgrBold)+" "+paint("switch to Codex", sgrFaint))
	equal(t, plain[23], boardKeys("open task"))
	contains(t, styled[23], paint("?", sgrBold)+" "+paint("all keys", sgrFaint))

	// Down walks every card in display order, crossing sections.
	key(m, tea.KeyDown, 0)
	styled, plain = screen(t, m)
	equal(t, m.card, "task-b1")
	equal(t, styled[5], "    Wait one"+strings.Repeat(" ", 120-12-7)+paint("task-w1", sgrFaint))
	equal(t, styled[7], banded(listed("  ", "Block one", "task-b1")))
	contains(t, styled[4], paint("Waiting for user", sgrBold)+paint(" 1", sgrFaint))
	contains(t, styled[6], paint("Blocked", sgrBold, sgrMagenta))
	equal(t, plain[21], "Task      task-b1 · Ship · Blocked · rev 1")

	// The strip shows the summary after the identity in normal weight.
	for range 3 {
		key(m, tea.KeyDown, 0)
	}
	styled, plain = screen(t, m)
	equal(t, m.card, "task-q1")
	equal(t, plain[21], "Task      task-q1 · Ship · Queued · rev 3   Delivered · external PR")
	equal(t, styled[21], stripTask("task-q1", " · Ship · Queued · rev 3")+"   Delivered · external PR")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "task-c1")
	_, plain = screen(t, m)
	equal(t, plain[21], "Task      task-c1 · Ship · Complete · rev 1")

	// A stale board draws the band and marker faint, like the selected tab.
	m.loadErr = daemon.ErrUnavailable
	styled, _ = screen(t, m)
	equal(t, styled[14], banded(listed("  ", "Done one", "task-c1"), sgrFaint))
}

// Left and Right jump to the first card of the previous or next status that
// has cards; Up and Down walk every card and stop at either end.
func TestBoardListNavigation(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	walk := func(code rune, want ...tracking.TaskID) {
		t.Helper()
		for _, id := range want {
			key(m, code, 0)
			equal(t, m.card, id)
		}
	}
	equal(t, m.card, "task-w1")
	walk(tea.KeyUp, "task-w1")
	walk(tea.KeyRight, "task-b1", "task-r1", "task-q1", "task-c1", "task-c1")
	walk(tea.KeyUp, "task-q1", "task-r2")
	walk(tea.KeyLeft, "task-b1", "task-w1", "task-w1")
	walk(tea.KeyDown, "task-b1", "task-r1", "task-r2", "task-q1", "task-c1", "task-c1")

	// Without a selection every arrow starts from the first card.
	for _, code := range []rune{tea.KeyUp, tea.KeyDown, tea.KeyLeft, tea.KeyRight} {
		m.card = ""
		walk(code, "task-w1")
	}

	// Display order is who has to act first, whatever the page order.
	snapshot := boardSnapshot()
	snapshot.Cards = append(snapshot.Cards, tracking.OverviewCard{TaskID: "task-f1", Revision: 2, Title: "Fail one",
		Status: tracking.StatusFailed, Attention: true})
	m = desktopBoard(t, snapshot)
	styled, plain := screen(t, m)
	equal(t, plain[6], heading("✕ Failed 1"))
	equal(t, styled[6], paint("✕", sgrRed)+" "+paint("Failed", sgrBold)+paint(" 1", sgrFaint)+
		paint(" "+strings.Repeat("─", 120-11), sgrFaint))
	equal(t, plain[7], listed("! ", "Fail one", "task-f1"))
	walk(tea.KeyRight, "task-f1", "task-b1")
	walk(tea.KeyUp, "task-f1", "task-w1")

	// A page whose cards are all in one status starts on its first card.
	snapshot.Cards = []tracking.OverviewCard{{TaskID: "task-x1", Title: "Only", Status: tracking.StatusComplete}}
	m = desktopBoard(t, snapshot)
	equal(t, m.card, "task-x1")
	walk(tea.KeyLeft, "task-x1")
	walk(tea.KeyRight, "task-x1")

	// Left and Right without cards are no-ops.
	snapshot.Cards = nil
	m = desktopBoard(t, snapshot)
	for _, code := range []rune{tea.KeyLeft, tea.KeyRight, tea.KeyUp, tea.KeyDown} {
		walk(code, "")
	}
}

// Space collapses the status holding the selection to its header, which
// becomes a selectable row; Space or Enter on that header expands it again.
func TestBoardCollapseStatuses(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	space := func() tea.Cmd { return key(m, tea.KeySpace, 0) }
	at := func(card tracking.TaskID, heading tracking.Status) {
		t.Helper()
		equal(t, m.card, card)
		equal(t, m.heading, heading)
	}
	rule := func(head string) string {
		return paint(" "+strings.Repeat("─", 120-ansi.StringWidth(head)-1), sgrFaint)
	}
	key(m, tea.KeyDown, 0)
	if space() != nil {
		t.Fatal("collapse returned a command")
	}
	at("", tracking.StatusBlocked)
	styled, plain := screen(t, m)
	equal(t, plain[6], heading("■ Blocked 1 ▸"))
	equal(t, styled[6], paint(heading("■ Blocked 1 ▸"), sgrReverse, sgrBold))
	equal(t, plain[7], heading("◐ Running 2"))
	// The collapsed status replaces the Task row and Enter expands it.
	equal(t, plain[21], "Blocked · 1 collapsed")
	equal(t, styled[21], paint("Blocked · 1 collapsed", sgrFaint))
	// A collapsed header offers no dispatch, so there is no Run row.
	equal(t, plain[22], "")
	equal(t, plain[23], boardKeys("expand"))

	// Up and Down stop on the collapsed header instead of its cards.
	key(m, tea.KeyUp, 0)
	at("task-w1", "")
	styled, _ = screen(t, m)
	equal(t, styled[6], paint("■", sgrYellow)+" "+paint("Blocked", sgrBold)+paint(" 1 ▸", sgrFaint)+rule("■ Blocked 1 ▸"))
	key(m, tea.KeyDown, 0)
	at("", tracking.StatusBlocked)
	key(m, tea.KeyDown, 0)
	at("task-r1", "")
	// Left and Right enter a collapsed status on its header.
	key(m, tea.KeyLeft, 0)
	at("", tracking.StatusBlocked)
	key(m, tea.KeyRight, 0)
	at("task-r1", "")
	key(m, tea.KeyLeft, 0)
	key(m, tea.KeyLeft, 0)
	at("task-w1", "")
	key(m, tea.KeyRight, 0)
	at("", tracking.StatusBlocked)

	// Enter on a collapsed header expands it without opening details.
	if key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("expanding a header opened details")
	}
	at("task-b1", "")
	_, plain = screen(t, m)
	equal(t, plain[6], heading("■ Blocked 1"))
	equal(t, plain[7], selectedRow(listed("  ", "Block one", "task-b1")))

	// Space on any card collapses its own status; Space on the header
	// expands it and selects its first card.
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	at("task-r2", "")
	space()
	at("", tracking.StatusRunning)
	space()
	at("task-r1", "")

	// A stale board reverses the selected header faint.
	space()
	m.loadErr = daemon.ErrUnavailable
	styled, _ = screen(t, m)
	equal(t, styled[8], paint(heading("◐ Running 2 ▸"), sgrReverse, sgrFaint))
	m.loadErr = nil

	// Without a selection Space does nothing.
	m.card, m.heading = "", ""
	space()
	at("", "")

	// Refreshes: a selected card that moves into a collapsed status hands
	// the selection to its header, and a header without cards is dropped.
	key(m, tea.KeyRight, 0)
	at("task-w1", "")
	for range 4 {
		key(m, tea.KeyRight, 0)
	}
	at("task-c1", "")
	space()
	key(m, tea.KeyUp, 0)
	at("task-q1", "")
	refreshed := boardSnapshot()
	refreshed.Cards[0].Status = tracking.StatusComplete
	m.save(loaded{location: m.selection, board: refreshed})
	at("", tracking.StatusComplete)
	_, plain = screen(t, m)
	contains(t, strings.Join(plain, "\n"), heading("✓ Complete 2 ▸"))
	refreshed.Cards = refreshed.Cards[1:5]
	m.save(loaded{location: m.selection, board: refreshed})
	at("", "")
	equal(t, m.collapsed[tracking.StatusComplete], true)

	// Collapsed statuses stay collapsed on another phase, which opens on a
	// collapsed header when that status comes first.
	key(m, tea.KeyUp, 0)
	space()
	at("", tracking.StatusWaitingForUser)
	m.open(location{owner: owner, phase: 2})
	at("", "")
	m.save(loaded{location: m.selection, board: boardSnapshot()})
	at("", tracking.StatusWaitingForUser)
	_, plain = screen(t, m)
	equal(t, plain[4], heading("◆ Waiting for user 1 ▸"))
	equal(t, plain[5], heading("■ Blocked 1"))
}

// The list scrolls silently to keep the selected card visible, without
// counters or more-markers.
func TestBoardListScrollsToSelection(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 12})
	_, plain := screen(t, m)
	// Header, tabs and metrics, then five list rows above the 4-row strip.
	equal(t, plain[3], heading("◆ Waiting for user 1"))
	equal(t, plain[7], heading("◐ Running 2"))
	equal(t, plain[8], strings.Repeat("─", 120))
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "task-c1")
	_, plain = screen(t, m)
	for i, line := range []string{
		listed("  ", "Run two", "task-r2"),
		heading("○ Queued 1"),
		listed("  ", "Queue one", "task-q1"),
		heading("✓ Complete 1"),
		selectedRow(listed("  ", "Done one", "task-c1")),
	} {
		equal(t, plain[3+i], line)
	}
	equal(t, plain[9], "Task      task-c1 · Ship · Complete · rev 1")
	// Long titles end with an ellipsis ten cells before the short ID.
	snapshot := boardSnapshot()
	snapshot.Cards[3].Title = strings.Repeat("Long title ", 20)
	snapshot.Cards[3].TaskID = "0123456789abcdef0123456789abcdef"
	m = desktopBoard(t, snapshot)
	_, plain = screen(t, m)
	equal(t, plain[5], "▌   "+ansi.Truncate(strings.Repeat("Long title ", 20), 106, "…")+"  01234567")
	equal(t, plain[21], "Task      01234567 · Ship · Waiting for user · rev 1")
}

func TestBoardTabsKeepWidthAndDegradeWithoutCounts(t *testing.T) {
	snapshot := boardSnapshot()
	m := desktopBoard(t, snapshot)
	_, plain := screen(t, m)
	ship := plain[1]
	m.selection.phase = 0
	_, plain = screen(t, m)
	equal(t, ansi.StringWidth(plain[1]), ansi.StringWidth(ship))

	// Counts from an older daemon are absent, never invented.
	snapshot.PhaseCounts = nil
	m = desktopBoard(t, snapshot)
	_, plain = screen(t, m)
	equal(t, plain[1], " Overview   Backlog   Shaping   Build   QA   Ship   TAD ")

	// The next phase shows counts once its own snapshot loads.
	m = desktopBoard(t, boardSnapshot())
	cmd := key(m, tea.KeyTab, 0)
	_, plain = screen(t, m)
	equal(t, plain[1], " Overview   Backlog   Shaping   Build   QA   Ship   TAD ")
	equal(t, strings.HasSuffix(plain[0], "Loading…"), true)
	apply(m, cmd)
	_, plain = screen(t, m)
	equal(t, plain[1], " Overview 7   Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	// A different project never shows another project's counts.
	m.open(location{owner: another})
	_, plain = screen(t, m)
	equal(t, plain[1], " Overview   Backlog   Shaping   Build   QA   Ship   TAD ")
}

func TestBoardMetricsExpandAndStates(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	key(m, 'm', 0)
	styled, plain := screen(t, m)
	equal(t, plain[2], "7d  Delivered 3 impl · 1 parent · 0 PR   WIP 4   Deploys 2 +1 untimed   TAD 3/4   ! evidence gaps")
	equal(t, plain[3], "to Dec 09 15:04Z   m less")
	contains(t, styled[2], paint("! evidence gaps", sgrYellow))
	contains(t, styled[2], paint("Deploys ", sgrFaint)+paint("2", sgrBold))
	equal(t, plain[5], heading("◆ Waiting for user 1"))
	equal(t, plain[6], selectedRow(listed("  ", "Wait one", "task-w1")))

	// Stale metrics stay labelled in both forms.
	m.loadErr = daemon.ErrUnavailable
	styled, plain = screen(t, m)
	equal(t, plain[3], "to Dec 09 15:04Z   stale   m less")
	contains(t, styled[3], paint("stale", sgrYellow))
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   ! gaps   stale   m quota, throughput, tokens")

	snapshot := boardSnapshot()
	v := snapshot.Metrics.MetricsValues
	v.History.WorkflowGaps, v.Deployments.ObservedWithoutActual = 0, 0
	m = desktopBoard(t, snapshot)
	_, plain = screen(t, m)
	equal(t, plain[2], "7d Delivered 3 impl · 1 parent · 0 PR   WIP 4   TAD 3/4   m quota, throughput, tokens")
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "7d  Delivered 3 impl · 1 parent · 0 PR   WIP 4   Deploys 2   TAD 3/4")

	snapshot.Metrics = &tracking.MetricsReport{}
	m = desktopBoard(t, snapshot)
	_, plain = screen(t, m)
	equal(t, plain[2], "Metrics catching up")
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "Metrics catching up")
	snapshot.Metrics = nil
	m = desktopBoard(t, snapshot)
	styled, plain = screen(t, m)
	equal(t, plain[2], "Metrics unavailable")
	equal(t, styled[2], paint("Metrics unavailable", sgrFaint))
}

func TestBoardHeaderPagesAndConnection(t *testing.T) {
	snapshot := boardSnapshot()
	var fail error
	pages := map[tracking.TaskID]tracking.TaskID{"": "task-b", "task-b": "task-c", "task-c": ""}
	m := New(t.Context(), fakeReader{board: func(_ context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		s := snapshot
		s.OverviewRequest, s.Next = q, pages[q.After]
		return s, fail
	}}, owner, false)
	m.selection.phase = 5
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	_, plain := screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "p1 ›  ● live · as of 15:04:05Z"), true)
	apply(m, key(m, tea.KeyPgDown, 0))
	_, plain = screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "‹ p2 ›  ● live · as of 15:04:05Z"), true)
	apply(m, key(m, tea.KeyPgDown, 0))
	_, plain = screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "‹ p3  ● live · as of 15:04:05Z"), true)

	// A disconnected daemon keeps the stale board and names its age in the
	// header instead of adding rows.
	fail = daemon.ErrUnavailable
	apply(m, key(m, 'r', 0))
	styled, plain := screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "‹ p3  ✕ daemon disconnected · stale since 15:04:05Z"), true)
	contains(t, styled[0], paint("✕ daemon disconnected", sgrRed))
	equal(t, plain[1], " Overview 7   Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	equal(t, plain[5], selectedRow(listed("  ", "Wait one", "task-w1")))
	equal(t, plain[21], "Task      task-w1 · Ship · Waiting for user · rev 1")
	fail = fmt.Errorf("secret provider detail")
	apply(m, key(m, 'r', 0))
	_, plain = screen(t, m)
	equal(t, strings.HasSuffix(plain[0], "✕ snapshot unavailable · stale since 15:04:05Z"), true)
	if strings.Contains(strings.Join(plain, "\n"), "secret") {
		t.Fatal("rendered raw error")
	}

	// A long project name is truncated before the status.
	snapshot.Name = strings.Repeat("Long name ", 30)
	fail = nil
	m.pages = nil
	apply(m, m.open(location{owner: owner}))
	_, plain = screen(t, m)
	equal(t, ansi.StringWidth(plain[0]), 120)
	equal(t, strings.HasSuffix(plain[0], "…  p1 ›  ● live · as of 15:04:05Z"), true)

	// No cards for this phase on the whole page.
	snapshot.Cards = nil
	apply(m, key(m, 'r', 0))
	styled, plain = screen(t, m)
	equal(t, plain[4], "no cards on this page")
	equal(t, styled[4], paint("no cards on this page", sgrFaint))
	// No card selected: the Task row says so and there is no Run row.
	equal(t, plain[21], "Task      No card selected")
	equal(t, styled[21], paint("Task      ", sgrFaint)+paint("No card selected", sgrFaint))
	equal(t, plain[22], "")
	equal(t, plain[23], boardKeys("open task"))
}

func TestBoardHelpOverlay(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	before := m.View().Content
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	styled, plain := screen(t, m)
	equal(t, plain[0], "Keys · Board")
	contains(t, styled[0], paint("Keys · Board", sgrBold))
	text := strings.Join(plain, "\n")
	for _, want := range []string{"Tab / Shift-Tab", "Expand or collapse metrics", "Open the project inbox", "Previous or next page",
		"Overview, then each phase", "Ctrl-F", "Overview searches every phase", "Clear the search"} {
		contains(t, text, want)
	}
	for _, want := range []string{"Move through every card", "Jump to the previous or next status", "Collapse or expand the selected status"} {
		contains(t, text, want)
	}
	// Keys other than close and quit are ignored while the overlay is open.
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "task-w1")
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	equal(t, m.View().Content, before)
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	key(m, tea.KeyEscape, 0)
	equal(t, m.View().Content, before)
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	if key(m, 'q', 0) == nil {
		t.Fatal("q did not quit from the key overlay")
	}

	m.help = false
	m.open(location{})
	m.save(loaded{projects: tracking.Page[tracking.Project]{Items: []tracking.Project{{ID: owner, Name: "Alpha"}}}})
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	_, plain = screen(t, m)
	equal(t, plain[0], "Keys · Projects")
	contains(t, strings.Join(plain, "\n"), "Choose a project")
}

func TestHelpOverlayFollowsDetailViews(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	help := func() string {
		t.Helper()
		_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
		_, plain := screen(t, m)
		_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
		return strings.Join(plain, "\n")
	}
	for _, c := range []struct {
		at    detailLocation
		title string
		keys  []string
	}{
		{detailLocation{panel: summary}, "Keys · Summary", []string{"Workflow actions: decisions and native sessions", "Run the phase skill in the harness", "Next or previous section",
			"Select a section header", "Scroll a line", "Scroll a page", "Collapse or expand the selected section",
			"Expand or collapse every section"}},
		{detailLocation{panel: native}, "Keys · Native", []string{"Select a record, or scroll without records", "Scroll a line"}},
		{detailLocation{panel: artifacts}, "Keys · Artifacts", []string{"Browse versions of the selected artifact", "Preview the selected version"}},
		{detailLocation{panel: monitoring}, "Keys · Monitoring", []string{"Preview the linked QA report"}},
		{detailLocation{panel: inbox}, "Keys · Inbox", []string{"Read the selected entry", "Back to the board", "Scroll a line",
			"Previous or next page of records, or scroll a page"}},
		{detailLocation{panel: inboxEntry}, "Keys · Inbox entry", []string{"Open the entry's task", "Preview the selected evidence",
			"Select evidence, or scroll without evidence", "Scroll a line", "Scroll a page"}},
		{detailLocation{panel: versions}, "Keys · Artifact versions", []string{"Preview the selected version", "Scroll a line"}},
		{detailLocation{panel: preview}, "Keys · Artifact preview", []string{"Scroll a line", "Scroll a page", "Workflow actions: decisions and native sessions"}},
	} {
		at := c.at
		at.owner, at.task = owner, f.value.ID
		m.details = []detailState{{detailLocation: at}}
		text := help()
		contains(t, text, c.title)
		for _, want := range c.keys {
			contains(t, text, want)
		}
	}

	// The action menu and review have their own keys.
	m.details = []detailState{{detailLocation: detailLocation{owner: owner, task: f.value.ID}}}
	d := m.detail()
	d.confirmation = &confirmation{items: []intent{{label: "Stop"}}}
	contains(t, help(), "Review the selected action")
	d.confirmation.chosen = true
	contains(t, help(), "Confirm the displayed subject")

	// While an audit input is active, ? is typed rather than opening keys.
	d.confirmation.inputs = []inputField{{label: "Actor", prompt: "Actor (audit label)"}}
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	equal(t, m.help, false)
	equal(t, d.confirmation.text, "?")
}

func TestBoardSmallSizesStaySane(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	for _, expanded := range []bool{false, true} {
		m.metricsOpen = expanded
		for width := 20; width <= 190; width += 9 {
			for height := 8; height <= 30; height += 5 {
				_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
				_, plain := screen(t, m)
				if !strings.HasPrefix(plain[0], "Shipit") && width > 60 {
					t.Fatalf("missing header at %dx%d: %q", width, height, plain[0])
				}
			}
		}
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 19, Height: 30})
	contains(t, m.View().Content, "Terminal too small")
}

// Phase counts belong to the snapshot on screen: none while the current
// request has no data, and faint like the stale board after a failed refresh.
func TestPhaseCountsFollowTheDisplayedSnapshot(t *testing.T) {
	fail := false
	m := desktopBoard(t, boardSnapshot())
	m.reader = fakeReader{board: func(context.Context, tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		if fail {
			return tracking.OverviewSnapshot{}, daemon.ErrUnavailable
		}
		return boardSnapshot(), nil
	}}
	styled, plain := screen(t, m)
	contains(t, plain[1], " Ship 6 ")
	contains(t, styled[1], paint(" Ship 6 ", sgrReverse, sgrBold))

	// A refresh failure keeps the last snapshot and its counts, rendered faint.
	fail = true
	apply(m, m.load())
	styled, plain = screen(t, m)
	contains(t, plain[0], "daemon disconnected")
	contains(t, styled[1], paint(" Ship 6 ", sgrReverse, sgrFaint))
	contains(t, styled[1], paint(" Backlog 1 ", sgrFaint))

	// Another phase has no data until it loads, so no counts are shown.
	cmd := key(m, tea.KeyTab, 0)
	_, plain = screen(t, m)
	if strings.Contains(plain[1], "Ship 6") || strings.Contains(plain[1], "Backlog 1") {
		t.Fatalf("counts shown while the phase is loading: %q", plain[1])
	}
	apply(m, cmd)
	_, plain = screen(t, m)
	contains(t, plain[0], "daemon disconnected")
	if strings.Contains(plain[1], "Ship 6") || strings.Contains(plain[1], "Backlog 1") {
		t.Fatalf("counts from an older snapshot remain without data: %q", plain[1])
	}
	contains(t, plain[1], " Ship ")

	fail = false
	apply(m, m.load())
	styled, _ = screen(t, m)
	contains(t, styled[1], paint(" Ship 6 ", sgrFaint))
	contains(t, styled[1], paint(" TAD 0 ", sgrReverse, sgrBold))
}
