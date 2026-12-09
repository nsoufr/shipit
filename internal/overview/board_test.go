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
	m.selection.phase = 4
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

func row(cells ...string) string {
	for i, cell := range cells {
		cells[i] = cell + strings.Repeat(" ", 27-ansi.StringWidth(cell))
	}
	return strings.Join(cells, " │ ")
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
	equal(t, plain[1], " Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	contains(t, styled[1], paint(" Ship 6 ", sgrReverse, sgrBold))
	contains(t, styled[1], paint(" Backlog 1 ", sgrFaint))

	// Collapsed metrics keep populations separate and flag gaps.
	equal(t, plain[2], "Delivered 3·1·0  WIP 4  TAD 3/4  ! gaps   m more")
	contains(t, styled[2], paint("Delivered ", sgrFaint)+paint("3·1·0", sgrBold))
	contains(t, styled[2], paint("! gaps", sgrYellow))
	contains(t, styled[2], paint("m", sgrBold)+" "+paint("more", sgrFaint))

	// Four 27-column status lanes with a hidden-column marker.
	equal(t, plain[4], row("Queued 1", "Running 2", "Waiting for user 1", "Blocked 1"+strings.Repeat(" ", 16)+"2›"))
	contains(t, styled[4], paint("Queued", sgrBold, sgrCyan)+paint(" 1", sgrFaint))
	contains(t, styled[4], paint("Running", sgrBold)+paint(" 2", sgrFaint))
	contains(t, styled[4], paint("2›", sgrFaint))
	rule := strings.Repeat("─", 27)
	equal(t, plain[5], row(rule, rule, rule, rule))
	contains(t, styled[5], paint(rule, sgrFaint))
	contains(t, styled[5], paint(" │ ", sgrFaint))
	equal(t, plain[6], row("›   Queue one", "  ! Run one", "    Wait one", "    Block one"))
	contains(t, styled[6], paint("› ", sgrCyan)+"  "+paint("Queue one", sgrBold))
	contains(t, styled[6], "  "+paint("!", sgrBold, sgrYellow)+" Run one")
	equal(t, plain[7], row("", "    Run two", "", ""))
	for _, line := range plain[8:20] {
		equal(t, strings.TrimSpace(line), "")
	}

	// The selected-card strip is pinned to the bottom four rows.
	equal(t, plain[20], strings.Repeat("─", 120))
	equal(t, plain[21], "Queue one  task-q1 · rev 3 · Queued")
	contains(t, styled[21], paint("Queue one", sgrBold)+paint("  task-q1 · rev 3 · Queued", sgrFaint))
	equal(t, plain[22], "Delivered · external PR")
	contains(t, styled[22], paint("Delivered · external PR", sgrFaint))
	equal(t, plain[23], "? keys  ⏎ details  i inbox  q quit")
	contains(t, styled[23], paint("?", sgrBold)+" "+paint("keys", sgrFaint))

	// Moving right past the window hides earlier columns on the left.
	for range 5 {
		key(m, tea.KeyRight, 0)
	}
	styled, plain = screen(t, m)
	equal(t, plain[4], row("‹2 Waiting for user 1", "Blocked 1", "Failed 0", "Complete 1"))
	contains(t, styled[4], paint("‹2 ", sgrFaint))
	contains(t, styled[4], paint("Complete", sgrBold, sgrCyan))
	equal(t, plain[6], row("    Wait one", "    Block one", "— empty", "›   Done one"))
	contains(t, styled[6], paint("— empty", sgrFaint))
	equal(t, plain[21], "Done one  task-c1 · rev 1 · Complete")
	equal(t, plain[22], "")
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
	equal(t, plain[1], " Backlog   Shaping   Build   QA   Ship   TAD ")

	// The next phase shows counts once its own snapshot loads.
	m = desktopBoard(t, boardSnapshot())
	cmd := key(m, tea.KeyTab, 0)
	_, plain = screen(t, m)
	equal(t, plain[1], " Backlog   Shaping   Build   QA   Ship   TAD ")
	equal(t, strings.HasSuffix(plain[0], "Loading…"), true)
	apply(m, cmd)
	_, plain = screen(t, m)
	equal(t, plain[1], " Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	// A different project never shows another project's counts.
	m.open(location{owner: another})
	_, plain = screen(t, m)
	equal(t, plain[1], " Backlog   Shaping   Build   QA   Ship   TAD ")
}

func TestBoardMetricsExpandAndStates(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	key(m, 'm', 0)
	styled, plain := screen(t, m)
	equal(t, plain[2], "7d  Delivered 3 impl · 1 parent · 0 PR   WIP 4   Deploys 2 +1 untimed   TAD 3/4   ! evidence gaps")
	equal(t, plain[3], "to Dec 09 15:04Z   m less")
	contains(t, styled[2], paint("! evidence gaps", sgrYellow))
	contains(t, styled[2], paint("Deploys ", sgrFaint)+paint("2", sgrBold))
	equal(t, plain[5], row("Queued 1", "Running 2", "Waiting for user 1", "Blocked 1"+strings.Repeat(" ", 16)+"2›"))

	// Stale metrics stay labelled in both forms.
	m.loadErr = daemon.ErrUnavailable
	_, plain = screen(t, m)
	equal(t, plain[3], "to Dec 09 15:04Z  stale   m less")
	key(m, 'm', 0)
	_, plain = screen(t, m)
	equal(t, plain[2], "Delivered 3·1·0  WIP 4  TAD 3/4  ! gaps  stale   m more")

	snapshot := boardSnapshot()
	v := snapshot.Metrics.MetricsValues
	v.History.WorkflowGaps, v.Deployments.ObservedWithoutActual = 0, 0
	m = desktopBoard(t, snapshot)
	_, plain = screen(t, m)
	equal(t, plain[2], "Delivered 3·1·0  WIP 4  TAD 3/4   m more")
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
	equal(t, plain[1], " Backlog 1   Shaping 0   Build 0   QA 0   Ship 6   TAD 0 ")
	contains(t, plain[6], "Queue one")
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
	equal(t, plain[21], "No card selected")
}

func TestBoardHelpOverlay(t *testing.T) {
	m := desktopBoard(t, boardSnapshot())
	before := m.View().Content
	_, _ = m.Update(tea.KeyPressMsg{Code: '?', Text: "?"})
	styled, plain := screen(t, m)
	equal(t, plain[0], "Keys · Board")
	contains(t, styled[0], paint("Keys · Board", sgrBold))
	text := strings.Join(plain, "\n")
	for _, want := range []string{"Tab / Shift-Tab", "Expand or collapse metrics", "Open the project inbox", "Previous or next page"} {
		contains(t, text, want)
	}
	// Keys other than close and quit are ignored while the overlay is open.
	key(m, tea.KeyRight, 0)
	equal(t, m.column, 0)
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
		{detailLocation{panel: summary}, "Keys · Summary", []string{"Choose an action", "Next or previous section",
			"Select a record, or scroll without records", "Scroll a line", "Previous or next page of records, or scroll a page"}},
		{detailLocation{panel: native}, "Keys · Native", []string{"Select a record, or scroll without records", "Scroll a line"}},
		{detailLocation{panel: artifacts}, "Keys · Artifacts", []string{"Browse versions of the selected artifact", "Preview the selected version"}},
		{detailLocation{panel: monitoring}, "Keys · Monitoring", []string{"Preview the linked QA report"}},
		{detailLocation{panel: inbox}, "Keys · Inbox", []string{"Read the selected entry", "Back to the board", "Scroll a line",
			"Previous or next page of records, or scroll a page"}},
		{detailLocation{panel: inboxEntry}, "Keys · Inbox entry", []string{"Open the entry's task", "Preview the selected evidence",
			"Select evidence, or scroll without evidence", "Scroll a line", "Scroll a page"}},
		{detailLocation{panel: versions}, "Keys · Artifact versions", []string{"Preview the selected version", "Scroll a line"}},
		{detailLocation{panel: preview}, "Keys · Artifact preview", []string{"Scroll a line", "Scroll a page", "Choose an action"}},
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
