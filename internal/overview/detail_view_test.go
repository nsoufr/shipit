package overview

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/tracking"
)

var fakeNow = time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)

var escapeSequence = regexp.MustCompile("\x1b\\[[0-9;]*m")

// screen returns the visible layout of the current view, one entry per row.
func detailScreen(m *Model) []string {
	return strings.Split(ansi.Strip(m.View().Content), "\n")
}

func visible(m *Model) string {
	return ansi.Strip(m.View().Content)
}

// assertOnlyStyles proves the view carries SGR styles and nothing else that a
// terminal could interpret, and that no style is still active at a line end.
func assertOnlyStyles(t *testing.T, view string) {
	t.Helper()
	for i, line := range strings.Split(view, "\n") {
		active := ""
		for _, sequence := range escapeSequence.FindAllString(line, -1) {
			active = sequence
			if sequence == "\x1b[m" {
				active = ""
			}
		}
		if active != "" {
			t.Fatalf("line %d leaves style %q active: %q", i, active, line)
		}
		if rest := escapeSequence.ReplaceAllString(line, ""); strings.ContainsRune(rest, '\x1b') {
			t.Fatalf("line %d has a non-SGR escape: %q", i, line)
		}
	}
}

func fixedClock(m *Model) {
	for i := range m.details {
		m.details[i].now = func() time.Time { return fakeNow }
	}
}

func openFixture(t *testing.T, f *interactionFixture, at detailLocation) *Model {
	t.Helper()
	m := New(t.Context(), f, owner, false)
	m.width, m.height = 120, 24
	m.saved = loaded{board: tracking.OverviewSnapshot{OverviewRequest: tracking.OverviewRequest{ProjectID: owner}, Name: "Fixture project"}}
	m.hasData = true
	apply(m, m.openDetail(at))
	fixedClock(m)
	return m
}

func TestRelativeTimesUseTheInjectedClock(t *testing.T) {
	for _, tc := range []struct {
		at   time.Time
		want string
	}{
		{time.Time{}, "unknown"},
		{fakeNow, "2026-12-09 09:00:00Z (0s ago)"},
		{fakeNow.Add(-45 * time.Second), "2026-12-09 08:59:15Z (45s ago)"},
		{fakeNow.Add(-34*time.Minute - 59*time.Second), "2026-12-09 08:25:01Z (34m ago)"},
		{fakeNow.Add(-3 * time.Hour), "2026-12-09 06:00:00Z (3h ago)"},
		{fakeNow.Add(-50 * time.Hour), "2026-12-07 07:00:00Z (2d ago)"},
		{fakeNow.Add(5*time.Minute + 500*time.Millisecond), "2026-12-09 09:05:00Z (in 5m)"},
		{fakeNow.Add(30 * time.Second).In(time.FixedZone("BRT", -3*3600)), "2026-12-09 09:00:30Z (in 30s)"},
	} {
		d := detailState{now: func() time.Time { return fakeNow }}
		if got := d.when(tc.at); got != tc.want {
			t.Errorf("when(%v) = %q, want %q", tc.at, got, tc.want)
		}
	}
	// Decision subjects keep exact nanosecond UTC timestamps.
	if got := stamp(fakeNow.Add(time.Nanosecond)); got != "2026-12-09T09:00:00.000000001Z" {
		t.Fatalf("subject stamp changed: %q", got)
	}
	m := New(t.Context(), newInteractionFixture(t), owner, false)
	apply(m, m.openDetail(detailLocation{owner: owner, panel: inbox}))
	if got := m.detail().now(); time.Since(got) > time.Minute || got.IsZero() {
		t.Fatalf("default detail clock is not the real clock: %v", got)
	}
}

func TestTaskSummaryLayoutAt120x24(t *testing.T) {
	f := newInteractionFixture(t)
	f.graph.ParentID, f.graph.ChildIDs, f.graph.DependencyIDs = "parent-1", []tracking.TaskID{"child-1", "child-2"}, []tracking.TaskID{"dep-1"}
	f.value.Delivery = tracking.DeliveryOutcome{State: tracking.DeliveryDeployed, DeploymentID: "prod-7", Revision: "rev", Attempt: "a1",
		ActualAt: fakeNow.Add(-34 * time.Minute), ObservedAt: fakeNow.Add(-45 * time.Second), TimeSource: "probe"}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	rows := detailScreen(m)
	if len(rows) != 24 {
		t.Fatalf("details do not fill the 24-row terminal: %d rows %q", len(rows), rows)
	}
	if rows[0] != "Shipit / Fixture project / Original task" {
		t.Fatalf("breadcrumb = %q", rows[0])
	}
	// The dispatch panel is pinned between the breadcrumb and the tabs.
	for i, want := range []string{
		"╭─ Dispatch → Claude " + strings.Repeat("─", 44) + "╮",
		"│ [s]  Run skill  shipit-shape" + strings.Repeat(" ", 35) + "│",
		"│ [c]  Send a custom prompt" + strings.Repeat(" ", 38) + "│",
		"│ [h]  Switch to Codex" + strings.Repeat(" ", 43) + "│",
		"╰" + strings.Repeat("─", 64) + "╯",
	} {
		if rows[1+i] != want {
			t.Fatalf("dispatch panel row %d = %q, want %q", i, rows[1+i], want)
		}
	}
	if rows[6] != " Summary   Comments   Artifacts   Decisions   Monitoring   Native   Conversations " {
		t.Fatalf("tabs = %q", rows[6])
	}
	if rows[23] != "s run skill  c prompt  ? keys  tab view  ↑↓ section  space fold  a workflow actions  esc back" {
		t.Fatalf("pinned hints = %q", rows[23])
	}
	view := m.View().Content
	raw := strings.Split(view, "\n")
	if raw[0] != paint("Shipit / Fixture project / Original task", sgrBold) {
		t.Fatalf("breadcrumb is not bold: %q", raw[0])
	}
	if !strings.HasPrefix(raw[1], paint("╭─ ", sgrCyan)+paint("Dispatch → Claude", sgrBold, sgrCyan)) ||
		!strings.HasPrefix(raw[2], paint("│", sgrCyan)+" "+paint("[s]", sgrBold, sgrCyan)+"  Run skill  "+paint("shipit-shape", sgrBold)) {
		t.Fatalf("dispatch panel is not cyan with bold cyan keys: %q", raw[1:3])
	}
	if !strings.HasPrefix(raw[6], paint(" Summary ", sgrReverse, sgrBold)+" "+paint(" Comments ", sgrFaint)) {
		t.Fatalf("active tab is not reverse bold or others are not faint: %q", raw[6])
	}
	if !strings.HasPrefix(raw[23], paint("s", sgrBold)+" "+paint("run skill", sgrFaint)+"  "+paint("c", sgrBold)) {
		t.Fatalf("hint keys are not bold with faint labels: %q", raw[23])
	}
	// The first screen names the task, its state and project, then the
	// collapsible sections, each after a blank line with a ruled header.
	// The original report superseded by a different description starts
	// collapsed, and the reports come first.
	for i, want := range []string{
		"Task        task-1 · revision 4",
		"Phase       Shaping",
		"Status      ◆ Waiting for user",
		"Project     Fixture project · aaaaaaaa",
		"",
		ruledHeader("▸ Original report (1 line)"),
		"",
		ruledHeader("▾ Current description"),
		"Changed scope",
		"",
		ruledHeader("▾ Relationships (4)"),
		"Graph       bbbbbbbb",
		"Parent      parent-1",
		"Children    child-1, child-2",
		"Depends on  dep-1",
		"Dependents  none",
	} {
		if rows[7+i] != want {
			t.Fatalf("row %d = %q, want %q; screen %q", 7+i, rows[7+i], want, rows)
		}
	}
	for _, want := range []string{
		paint("Task        ", sgrFaint) + "task-1",
		paint("Status      ", sgrFaint) + paint("◆", sgrYellow) + " Waiting for user",
		paint("▸", sgrBold, sgrCyan) + " " + paint("Original report", sgrBold) + " " + paint("(1 line)", sgrFaint) +
			paint(" "+strings.Repeat("─", 120-ansi.StringWidth("▸ Original report (1 line)")-1), sgrFaint),
		paint("▾", sgrFaint) + " " + paint("Relationships", sgrBold) + " " + paint("(4)", sgrFaint) +
			paint(" "+strings.Repeat("─", 120-ansi.StringWidth("▾ Relationships (4)")-1), sgrFaint),
	} {
		contains(t, view, want)
	}
	if strings.Contains(visible(m), f.graph.GraphRevision) {
		t.Fatalf("Summary shows the full graph revision instead of its short form: %q", visible(m))
	}
	assertOnlyStyles(t, view)
	// Release and delivery are below the fold and stay reachable by moving
	// to their sections.
	for range 20 {
		key(m, tea.KeyDown, 0)
	}
	contains(t, m.View().Content, paint("Delivery", sgrBold))
	text := visible(m)
	for _, want := range []string{
		ruledHeader("▾ Release"),
		"PR          none",
		"Plan        none released",
		ruledHeader("▾ Delivery"),
		"Deployment  prod-7 · revision rev · attempt a1",
	} {
		contains(t, text, want)
	}
	// The rest of the delivery is a page down, below the pinned panel.
	key(m, tea.KeyPgDown, 0)
	for _, want := range []string{
		"Actual      2026-12-09 08:26:00Z (34m ago)",
		"Observed    2026-12-09 08:59:15Z (45s ago)",
		"Time source probe",
	} {
		contains(t, visible(m), want)
	}
	// Page Up returns to the top of the Summary.
	key(m, tea.KeyPgUp, 0)
	for _, want := range []string{
		paint("Task        ", sgrFaint) + "task-1",
		paint("Relationships", sgrBold),
	} {
		contains(t, m.View().Content, want)
	}
	assertOnlyStyles(t, m.View().Content)
	// The report sections lead and are reachable again by moving up.
	for range 20 {
		key(m, tea.KeyUp, 0)
	}
	contains(t, m.View().Content, paint("Original report", sgrBold))
	contains(t, m.View().Content, paint("Current description", sgrBold))
	contains(t, visible(m), "Changed scope")
	if rows := detailScreen(m); rows[23] != "s run skill  c prompt  ? keys  tab view  ↑↓ section  space fold  a workflow actions  esc back" ||
		rows[1] != "╭─ Dispatch → Claude "+strings.Repeat("─", 44)+"╮" {
		t.Fatalf("panel or hints are not pinned while scrolled: %q / %q", rows[1], rows[23])
	}
}

// ruledHeader is a Summary section header at the 120-cell reference width:
// the fold marker, name and hint, then a rule to the right edge.
func ruledHeader(head string) string {
	return head + " " + strings.Repeat("─", 120-ansi.StringWidth(head)-1)
}

// Status and phase use the board's names; values the overview does not
// know are shown as recorded. The project row names the board when known.
func TestTaskSummaryNamesStatusPhaseAndProject(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status = tracking.PhaseBuild, tracking.StatusFailed
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	contains(t, visible(m), "Phase       Build")
	contains(t, m.View().Content, paint("Status      ", sgrFaint)+paint("✕", sgrRed)+" Failed")
	f.value.Status = tracking.StatusRunning
	apply(m, key(m, 'r', 0))
	contains(t, m.View().Content, paint("Status      ", sgrFaint)+"◐ Running")
	f.value.Phase, f.value.Status = "mystery\x1b[31m", "odd"
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Phase       mystery [31m")
	contains(t, visible(m), "Status      odd\n")
	assertOnlyStyles(t, m.View().Content)
	// Without the matching board the project is its short ID alone.
	m.saved.board.ProjectID = another
	contains(t, visible(m), "Project     aaaaaaaa\n")
	m.saved.board.ProjectID, m.hasData = owner, false
	contains(t, visible(m), "Project     aaaaaaaa\n")
}

// Empty relationships collapse to one row; PR and plan say none rather
// than showing zero values, and zero versions are omitted.
func TestTaskSummaryCollapsesEmptyRelationshipsAndRelease(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.height = 60
	text := visible(m)
	contains(t, text, ruledHeader("▾ Relationships (0)")+"\nnone · graph bbbbbbbb\n")
	contains(t, text, "PR          none\n")
	contains(t, text, "Plan        none released\n")
	for _, absent := range []string{"Parent ", "Children ", "Depends on ", "Dependents ", "head generation", "decision 0"} {
		if strings.Contains(text, absent) {
			t.Fatalf("empty summary shows %q: %q", absent, text)
		}
	}
	f.value.PR = tracking.PRRevision{Identity: "owner/repo#7", Revision: "cccc"}
	f.value.Plan = tracking.PlanVersion{ArtifactID: "released", Version: 6}
	apply(m, key(m, 'r', 0))
	text = visible(m)
	contains(t, text, `PR          PR "owner/repo#7" · head "cccc"`+"\n")
	contains(t, text, "Plan        released/6\n")
	f.value.PRHeadRevision, f.value.DecisionVersion = 2, 3
	apply(m, key(m, 'r', 0))
	text = visible(m)
	contains(t, text, `PR          PR "owner/repo#7" · head "cccc" · head generation 2`+"\n")
	contains(t, text, "Plan        released/6 · decision 3\n")
	f.value.BuildDecisionVersion = 5
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Plan        released/6 · decision 3 · Build decision 5\n")
	// Any relationship restores the full rows.
	f.graph.DependentIDs = []tracking.TaskID{"later"}
	apply(m, key(m, 'r', 0))
	text = visible(m)
	contains(t, text, "Graph       bbbbbbbb\nParent      none\nChildren    none\nDepends on  none\nDependents  later\n")
	if strings.Contains(text, "none · graph") {
		t.Fatalf("collapsed row shown with relationships: %q", text)
	}
	f.graphErr = errors.New("unverified")
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), ruledHeader("▾ Relationships (unavailable)")+"\nRelationship evidence unavailable\n")
}

// Next points to the release path only when the action chooser would offer
// Release from a reviewed plan preview.
func TestTaskSummaryNextRowFollowsReleaseConditions(t *testing.T) {
	const next = "Next        release a reviewed plan: Artifacts › ⏎ › a"
	for _, tc := range []struct {
		name  string
		edit  func(*interactionFixture)
		shown bool
	}{
		{"shaping waiting", func(*interactionFixture) {}, true},
		{"external review", func(f *interactionFixture) { f.value.ExternalReview = true }, false},
		{"stopped", func(f *interactionFixture) { f.value.Stopped = true }, false},
		{"build phase", func(f *interactionFixture) { f.value.Phase = tracking.PhaseBuild }, false},
		{"failed", func(f *interactionFixture) { f.value.Status = tracking.StatusFailed }, false},
		{"graph unavailable", func(f *interactionFixture) { f.graphErr = errors.New("unverified") }, false},
		{"parent", func(f *interactionFixture) { f.graph.ChildIDs = []tracking.TaskID{"child"} }, false},
	} {
		f := newInteractionFixture(t)
		tc.edit(f)
		m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
		rows := detailScreen(m)
		if got := rows[10] == next; got != tc.shown {
			t.Errorf("%s: Next row shown=%v, want %v: %q", tc.name, got, tc.shown, rows[7:13])
		}
		if tc.shown && rows[11] != "Project     Fixture project · aaaaaaaa" {
			t.Errorf("%s: Next is not between Status and Project: %q", tc.name, rows[7:13])
		}
	}
}

// Prose wraps at word boundaries within 100 columns; long tokens still
// break, and exact values keep hard wrapping at the full width.
func TestProseRowsWrapAtWordsWithinProseWidth(t *testing.T) {
	lines, _, _ := layoutRows([]detailRow{proseRow("aaaa bbbb shipit cc")}, 12)
	equal(t, strings.Join(lines, "|"), "aaaa bbbb|shipit cc")
	lines, _, _ = layoutRows([]detailRow{proseRow(strings.Repeat("x", 25))}, 10)
	equal(t, strings.Join(lines, "|"), "xxxxxxxxxx|xxxxxxxxxx|xxxxx")
	lines, _, _ = layoutRows([]detailRow{textRow("aaaa bbbb shipit cc"), fieldRow("Graph", strings.Repeat("g", 30))}, 24)
	equal(t, ansi.Strip(strings.Join(lines, "|")), "aaaa bbbb shipit cc|Graph       gggggggggggg|            gggggggggggg|            gggggg")
	lines, _, _ = layoutRows([]detailRow{textRow("aaaa bbbb shipit cc")}, 12)
	equal(t, strings.Join(lines, "|"), "aaaa bbbb sh|ipit cc")
	long := strings.Repeat("report words ", 30)
	lines, _, _ = layoutRows([]detailRow{proseRow(long), textRow(long)}, 120)
	if len(lines) != 4+4 {
		t.Fatalf("unexpected layout %q", lines)
	}
	for i, line := range lines[:4] {
		if w := ansi.StringWidth(line); w > proseWidth || !strings.HasSuffix(strings.TrimSpace(line), "words") && !strings.HasSuffix(strings.TrimSpace(line), "report") {
			t.Fatalf("prose line %d is %d columns or split a word: %q", i, w, lines)
		}
	}
	if ansi.StringWidth(lines[4]) != 120 {
		t.Fatalf("exact text did not use the full width: %q", lines)
	}

	// The report from the screenshot keeps "shipit" whole.
	f := newInteractionFixture(t)
	f.value.OriginalReport = strings.Repeat("word ", 19) + "ran shipit --json task get and saw nothing"
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	// The report superseded by the description starts collapsed; Space on
	// its selected header expands it.
	key(m, tea.KeySpace, 0)
	contains(t, visible(m), "\n"+strings.Repeat("word ", 19)+"ran\nshipit --json task get and saw nothing\n")
}

// Comments, previews and inbox messages and hints are prose.
func TestEvidenceProseWrapsAtWords(t *testing.T) {
	prose := strings.Repeat("evidence shipit ", 20)
	check := func(m *Model) {
		t.Helper()
		found := 0
		for _, line := range detailScreen(m) {
			if !strings.Contains(line, "evidence shipit") {
				continue
			}
			found++
			if ansi.StringWidth(line) > proseWidth {
				t.Fatalf("prose line exceeds %d columns: %q", proseWidth, line)
			}
			for _, word := range strings.Fields(line) {
				if word != "evidence" && word != "shipit" && word != "hint" {
					t.Fatalf("prose split a word: %q", line)
				}
			}
		}
		if found < 4 {
			t.Fatalf("prose not wrapped onto several lines: %q", detailScreen(m))
		}
	}
	f := newInteractionFixture(t)
	f.comment.Body, f.exportBody = prose, prose
	f.item.Message, f.item.ActionHint = prose, "hint "+prose
	check(openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: comments}))
	f.artifact.Size = int64(len(prose))
	f.exportMeta = f.artifact
	check(openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact}))
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	m.height = 60
	check(m)
	contains(t, visible(m), "\nhint evidence shipit")
}

func TestDetailBreadcrumbsAndHintsPerPanel(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inbox})
	rows := detailScreen(m)
	if rows[0] != "Shipit / Inbox" || rows[23] != "? keys  ⏎ read  esc board  q quit" {
		t.Fatalf("inbox frame = %q / %q", rows[0], rows[23])
	}
	apply(m, key(m, tea.KeyEnter, 0))
	fixedClock(m)
	rows = detailScreen(m)
	if rows[0] != "Shipit / Inbox / findings" || !strings.HasPrefix(rows[23], "? keys  ⏎ preview  t task  a workflow actions  esc back") {
		t.Fatalf("entry frame = %q / %q", rows[0], rows[23])
	}
	apply(m, key(m, tea.KeyEnter, 0))
	fixedClock(m)
	rows = detailScreen(m)
	if rows[0] != "Shipit / Fixture project / Original task / QA evidence  ]" || rows[23] != "s run skill  c prompt  ? keys  ↑↓ scroll  a workflow actions  esc back" {
		t.Fatalf("preview frame = %q / %q", rows[0], rows[23])
	}
	// Previews keep the exact recorded provenance timestamp.
	f.artifact.Provenance = tracking.Provenance{Source: tracking.SourceHuman, Author: "Reviewer"}
	f.artifact.RecordedAt = fakeNow.Add(-time.Nanosecond)
	f.exportMeta = f.artifact
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Provenance  human · author Reviewer · 2026-12-09T08:59:59.999999999Z")
	key(m, tea.KeyEscape, 0)
	// While a preview loads, its breadcrumb names the selected version.
	m.openDetail(detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: tracking.ArtifactVersion{ID: "plan", Version: 3, Title: "Plan v3"}})
	if rows := detailScreen(m); rows[0] != "Shipit / Fixture project / Plan v3" || rows[2] != "Loading current evidence…" {
		t.Fatalf("loading preview frame = %q", rows[:3])
	}

	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: artifacts})
	if rows := detailScreen(m); rows[23] != "s run skill  c prompt  ? keys  tab view  ⏎ preview  v versions  a workflow actions  esc back" {
		t.Fatalf("artifact hints = %q", rows[23])
	}
	apply(m, key(m, 'v', 0))
	if rows := detailScreen(m); rows[0] != "Shipit / Fixture project / Original task / Artifact versions" ||
		rows[23] != "s run skill  c prompt  ? keys  ↑↓ select  ⏎ preview  esc back" || rows[6] != "" {
		t.Fatalf("versions frame = %q", rows)
	}
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: monitoring})
	if rows := detailScreen(m); rows[23] != "? keys  tab view  e report  a workflow actions  esc back" {
		t.Fatalf("monitoring hints = %q", rows[23])
	}
	// Without a matching board snapshot the project segment is omitted.
	m.saved.board.ProjectID = another
	if rows := detailScreen(m); rows[0] != "Shipit / Original task" {
		t.Fatalf("breadcrumb borrowed another project's name: %q", rows[0])
	}
	m.saved.board.ProjectID, f.value.Title = owner, strings.Repeat("long title ", 20)
	apply(m, key(m, 'r', 0))
	if rows := detailScreen(m); ansi.StringWidth(rows[0]) != 120 || !strings.HasSuffix(rows[0], "…") {
		t.Fatalf("breadcrumb was not truncated to the width: %q", rows[0])
	}
}

func TestInboxRowsSeparateReadStateFromResolution(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inbox})
	rows := detailScreen(m)
	if rows[2] != "› ● Findings message" || rows[3] != "    findings · open" {
		t.Fatalf("unread row = %q / %q", rows[2], rows[3])
	}
	view := m.View().Content
	for _, want := range []string{
		paint("›", sgrBold, sgrCyan) + " " + paint("●", sgrCyan) + " " + paint("Findings message", sgrBold),
		"    " + paint("findings · open", sgrFaint),
	} {
		contains(t, view, want)
	}
	f.item.Read = &tracking.InboxRead{Actor: "reader", At: fakeNow}
	f.item.Resolution = &tracking.InboxResolution{InboxResolutionInput: tracking.InboxResolutionInput{Disposition: tracking.InboxDismissed}}
	apply(m, key(m, 'r', 0))
	rows = detailScreen(m)
	if rows[2] != "› ○ Findings message" || rows[3] != "    findings · resolved · dismissed" {
		t.Fatalf("read row = %q / %q", rows[2], rows[3])
	}
	contains(t, m.View().Content, paint("○", sgrFaint)+" Findings message")
	// Read and resolution are independent: an unread entry can be resolved.
	f.item.Read = nil
	apply(m, key(m, 'r', 0))
	if rows := detailScreen(m); rows[2] != "› ● Findings message" || rows[3] != "    findings · resolved · dismissed" {
		t.Fatalf("resolution changed the read marker: %q", rows[2:4])
	}
	// A wrapped unread message keeps its style on every line and never bleeds.
	f.item.Message = strings.Repeat("unread wrapped message ", 12)
	apply(m, key(m, 'r', 0))
	view = m.View().Content
	assertOnlyStyles(t, view)
	raw := strings.Split(view, "\n")
	if !strings.HasPrefix(raw[3], "    \x1b[1m") || !strings.HasSuffix(raw[3], "\x1b[m") {
		t.Fatalf("wrapped continuation lost its style: %q", raw[3])
	}
	if rows := detailScreen(m); rows[5] != "    findings · resolved · dismissed" {
		t.Fatalf("wrapped message displaced the state line: %q", rows[2:5])
	}
	// Moving the selection away leaves no pointer.
	m.detail().index = -1
	if rows := detailScreen(m); !strings.HasPrefix(rows[2], "  ● unread") {
		t.Fatalf("unselected row = %q", rows[2])
	}
}

func TestInboxEntryUsesAlignedLabels(t *testing.T) {
	f := newInteractionFixture(t)
	f.item.CreatedAt = fakeNow.Add(-2 * time.Hour)
	f.item.Read = &tracking.InboxRead{Actor: "reader", At: fakeNow.Add(-time.Hour)}
	f.item.Resolution = &tracking.InboxResolution{At: fakeNow.Add(-90 * time.Second), InboxResolutionInput: tracking.InboxResolutionInput{
		Actor: "resolver", Disposition: tracking.InboxAcknowledged, Note: "checked"}}
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	text := visible(m)
	for _, want := range []string{
		"Entry       inbox-1 · revision 3",
		"Kind        findings",
		"Read        by reader · 2026-12-09 08:00:00Z (1h ago)",
		"Resolution  acknowledged by resolver · 2026-12-09 08:58:30Z (1m ago)",
		"Note        checked",
		"Created     2026-12-09 07:00:00Z (2h ago)",
		"› evidence/2",
		"Never execute this hint",
	} {
		contains(t, text, want)
	}
	contains(t, m.View().Content, paint("Read        ", sgrFaint)+"by reader")
	contains(t, m.View().Content, paint("Recorded hint", sgrBold))
	assertOnlyStyles(t, m.View().Content)
	f.item.Read, f.item.Resolution = nil, nil
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Read        unread")
	contains(t, visible(m), "Resolution  open")
}

func TestSelectedRecordStaysVisibleFarDownThePage(t *testing.T) {
	f := newInteractionFixture(t)
	f.item.Kind = tracking.InboxMissedTAD
	jobs := make([]tracking.TADJob, 30)
	for i := range jobs {
		jobs[i] = tracking.TADJob{Due: fakeNow, Intent: fakeNow, State: tracking.TADSkipped, Revision: uint64(i + 1)}
	}
	jobs[27].Notice = f.item.ID
	// Provider text that imitates a selection marker must not move the viewport.
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision, BlockedReason: "› Window 1 fake\n> Window 2 fake",
		Schedule: &tracking.TADSchedule{ID: "schedule", Jobs: jobs}}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: monitoring, entry: f.item.ID})
	if m.detail().index != 27 {
		t.Fatalf("linked window not selected: %d", m.detail().index)
	}
	text := visible(m)
	contains(t, text, "› Window 28 · skipped · revision 28")
	contains(t, text, "Intent      2026-12-09 09:00:00Z (0s ago)")
	if strings.Contains(text, "fake") {
		t.Fatalf("viewport anchored on provider text instead of the selection: %q", text)
	}
	for range 2 {
		key(m, tea.KeyDown, 0)
	}
	contains(t, visible(m), "› Window 30 · skipped")
	if rows := detailScreen(m); !strings.HasPrefix(rows[22], "  ") || !strings.Contains(rows[22], "Intent") {
		t.Fatalf("the selected record's second line is not on screen: %q", rows)
	}
	for range 29 {
		key(m, tea.KeyUp, 0)
	}
	contains(t, visible(m), "› Window 1 · skipped")
}

func TestHistoryAndNativeRowsUseLabelsAndSelectionGlyph(t *testing.T) {
	f := newInteractionFixture(t)
	f.artifact.RecordedAt = fakeNow.Add(-3 * time.Hour)
	f.artifact.Provenance = tracking.Provenance{Source: tracking.SourceHuman, Author: "Reviewer", Reference: "ref-9"}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: artifacts})
	text := visible(m)
	contains(t, text, "› QA evidence  ] · evidence/2 · 8 bytes")
	contains(t, text, "  Recorded    2026-12-09 06:00:00Z (3h ago) · human · author Reviewer · reference ref-9")
	contains(t, m.View().Content, paint("›", sgrBold, sgrCyan)+" QA evidence  ]")
	apply(m, key(m, tea.KeyTab, 0))
	fixedClock(m)
	contains(t, visible(m), "Decision    2 · repair")
	contains(t, visible(m), "PR source   intake-ref")
	contains(t, visible(m), "Source      commit "+strings.Repeat("a", 40))
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: comments})
	contains(t, visible(m), "Comment     comment")
	contains(t, visible(m), "Recorded    unknown · unknown source")
	f.status = tracking.NativeStatus{TaskID: f.value.ID, Candidates: []tracking.RunID{"first", "second"},
		Last: &tracking.NativeSession{AttemptID: "attempt", Adapter: "codex", State: tracking.NativeExited}}
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: native})
	contains(t, visible(m), "Attempt     attempt · codex · exited")
	contains(t, visible(m), "› Run first")
	contains(t, visible(m), "  Run second")
	assertOnlyStyles(t, m.View().Content)
}

// boxSubject reassembles the Subject value column of a confirmation box
// without trimming, so the exact displayed characters can be compared.
func boxSubject(t *testing.T, rows []string, width int) string {
	t.Helper()
	column := width - 4 - 9
	var subject []string
	inside := false
	for _, row := range rows {
		switch {
		case strings.HasPrefix(row, "│ Subject  "):
			inside = true
		case !strings.HasPrefix(row, "│          "):
			inside = false
		}
		if inside {
			value := ansi.Cut(row, 11, 11+column)
			subject = append(subject, value)
		}
	}
	if len(subject) == 0 {
		t.Fatalf("no subject in confirmation: %q", rows)
	}
	last := len(subject) - 1
	subject[last] = strings.TrimRight(subject[last], " ")
	return strings.Join(subject, "")
}

func TestConfirmationBoxShowsTheExactSubject(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase, f.value.Status = tracking.PhaseBuild, tracking.StatusFailed
	f.value.PR = tracking.PRRevision{Identity: "owner/‮repo#7", Revision: strings.Repeat("c", 40)}
	f.value.Plan = tracking.PlanVersion{ArtifactID: "released", Version: 6}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	key(m, 'a', 0)
	rows := detailScreen(m)
	contains(t, visible(m), "Workflow actions")
	contains(t, visible(m), "› Request repair")
	contains(t, visible(m), "  Return to shaping")
	contains(t, m.View().Content, paint("›", sgrBold, sgrCyan)+" Request repair")
	if rows[23] != "? keys  ↑↓ select  ⏎ review  esc cancel" {
		t.Fatalf("chooser hints = %q", rows[23])
	}
	key(m, tea.KeyEnter, 0)
	item := m.detail().confirmation.items[0]
	rows = detailScreen(m)
	box := slicesWithPrefix(rows, "┌", "└")
	if len(box) == 0 || box[0] != "┌─ Request repair "+strings.Repeat("─", 66-5-len("Request repair"))+"┐" {
		t.Fatalf("box top = %q", box)
	}
	for _, row := range box {
		if ansi.StringWidth(row) != 66 {
			t.Fatalf("box row is not 66 columns: %q", row)
		}
	}
	if got := boxSubject(t, rows, 66); got != item.subject {
		t.Fatalf("subject changed in the box:\n got %q\nwant %q", got, item.subject)
	}
	contains(t, visible(m), "│ Check    the daemon re-checks this subject before it applies")
	contains(t, visible(m), "│ Actor (audit label)")
	contains(t, visible(m), "│ > _")
	contains(t, visible(m), "│ ⏎ continue   esc cancel")
	if rows[23] != "? keys  ↑↓ scroll  esc cancel" && rows[23] != "↑↓ scroll  esc cancel" {
		t.Fatalf("collecting hints = %q", rows[23])
	}
	raw := m.View().Content
	contains(t, raw, "┌─ "+paint("Request repair", sgrBold)+" ")
	contains(t, raw, "│ "+paint("Subject ", sgrFaint)+" ")
	contains(t, raw, paint("⏎", sgrBold)+" continue   "+paint("esc", sgrBold)+" cancel")
	assertOnlyStyles(t, raw)
	enterText(m, "operator")
	contains(t, visible(m), "│ > operator_")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Actor    operator")
	contains(t, visible(m), "│ y confirm   esc cancel")
	contains(t, m.View().Content, paint("y", sgrBold)+" confirm   "+paint("esc", sgrBold)+" cancel")
	if rows := detailScreen(m); rows[23] != "? keys  ↑↓ scroll  esc cancel" {
		t.Fatalf("confirm hints = %q", rows[23])
	}
	key(m, tea.KeyEscape, 0)

	// Destructive actions title the box in red.
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, m.View().Content, "┌─ "+paint("Return to shaping", sgrBold, sgrRed)+" ")
	key(m, tea.KeyEscape, 0)
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, m.View().Content, "┌─ "+paint("Stop", sgrBold, sgrRed)+" ")
	key(m, tea.KeyEscape, 0)

	// A narrow terminal uses the full width and still never truncates.
	m.width = 40
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	rows = detailScreen(m)
	for _, row := range slicesWithPrefix(rows, "┌", "└") {
		if ansi.StringWidth(row) != 40 {
			t.Fatalf("narrow box row is not 40 columns: %q", row)
		}
	}
	if got := boxSubject(t, rows, 40); got != item.subject {
		t.Fatalf("narrow box changed the subject: %q", got)
	}
}

func TestConfirmationInputsAndDenialsStayInTheBox(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	text := visible(m)
	contains(t, text, "│ Enter a nonempty actor audit label")
	contains(t, m.View().Content, paint("Enter a nonempty actor audit label", sgrYellow))
	enterText(m, "actor")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Resolution note (optional)")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Actor    actor")
	contains(t, visible(m), "│ Note     (blank)")
	contains(t, visible(m), "┌─ Resolve · acknowledged ")
}

func TestDetailsRenderAtSmallSizesWithoutPanicking(t *testing.T) {
	f := newInteractionFixture(t)
	f.status = tracking.NativeStatus{TaskID: f.value.ID, Candidates: []tracking.RunID{"first"}}
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision, Schedule: &tracking.TADSchedule{
		ID: "s", Jobs: []tracking.TADJob{{State: tracking.TADMissed, Revision: 1}}}}
	for _, at := range []detailLocation{
		{owner: owner, panel: inbox},
		{owner: owner, panel: inboxEntry, entry: f.item.ID},
		{owner: owner, task: f.value.ID},
		{owner: owner, task: f.value.ID, panel: monitoring},
		{owner: owner, task: f.value.ID, panel: native},
		{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact},
	} {
		m := openFixture(t, f, at)
		for _, size := range [][2]int{{20, 8}, {21, 9}, {30, 10}, {1, 1}} {
			m.width, m.height = size[0], size[1]
			for _, step := range []func(){func() {}, func() { key(m, 'a', 0) }, func() { key(m, tea.KeyEnter, 0) }, func() { enterText(m, "x") }} {
				step()
				view := m.View().Content
				rows := strings.Split(ansi.Strip(view), "\n")
				if len(rows) > max(size[1], 2) {
					t.Fatalf("%v rendered %d rows at %v", at.panel, len(rows), size)
				}
				for _, row := range rows {
					if ansi.StringWidth(row) > max(size[0], 18) {
						t.Fatalf("%v row exceeds %v: %q", at.panel, size, row)
					}
				}
				assertOnlyStyles(t, view)
				for _, line := range m.detailView() {
					if ansi.StringWidth(line) > size[0] {
						t.Fatalf("%v detail line exceeds width %d: %q", at.panel, size[0], line)
					}
				}
			}
			key(m, tea.KeyEscape, 0)
		}
	}
}

func TestStyleBalanceAcrossWrappedLines(t *testing.T) {
	lines := balance([]string{"\x1b[1mbold start", "still bold\x1b[m plain", "plain", "\x1b[2mfaint", ""})
	want := []string{"\x1b[1mbold start\x1b[m", "\x1b[1mstill bold\x1b[m plain", "plain", "\x1b[2mfaint\x1b[m", ""}
	if fmt.Sprint(lines) != fmt.Sprint(want) {
		t.Fatalf("balance = %q", lines)
	}
	if paint("", sgrBold) != "" || paint("x") != "x" {
		t.Fatal("paint styled empty text or applied no codes")
	}
}

func slicesWithPrefix(rows []string, first, last string) []string {
	start := -1
	for i, row := range rows {
		if strings.HasPrefix(row, first) {
			start = i
		}
		if start >= 0 && strings.HasPrefix(row, last) {
			return rows[start : i+1]
		}
	}
	return nil
}

// An inbox entry whose long message follows selectable evidence keeps every
// line reachable by the scroll keys, from its header to the last message line.
func TestInboxEntryLongMessageEveryLineReachable(t *testing.T) {
	f := newInteractionFixture(t)
	var lines []string
	for i := 1; i <= 60; i++ {
		lines = append(lines, fmt.Sprintf("message line %02d", i))
	}
	f.item.Message = strings.Join(lines, "\n")
	m := openFixture(t, f, detailLocation{owner: owner, entry: f.item.ID, panel: inboxEntry})
	wants := []string{"Entry       inbox-1", "Kind        findings", "Read        unread", "Resolution  open",
		"message line 01", "message line 30", "message line 60", "evidence/2", "Never execute this hint"}
	seen := map[string]bool{}
	record := func() {
		text := visible(m)
		for _, want := range wants {
			if strings.Contains(text, want) {
				seen[want] = true
			}
		}
	}
	record()
	for _, k := range []rune{tea.KeyLeft, tea.KeyUp, tea.KeyPgUp, tea.KeyHome} {
		for range 100 {
			key(m, k, 0)
			record()
		}
	}
	for _, k := range []rune{tea.KeyRight, tea.KeyDown, tea.KeyPgDown} {
		for range 100 {
			key(m, k, 0)
			record()
		}
	}
	for _, want := range wants {
		if !seen[want] {
			t.Errorf("never visible at 120x24: %q", want)
		}
	}
	// The view returns from the bottom to the top.
	for range 100 {
		key(m, tea.KeyLeft, 0)
	}
	contains(t, visible(m), "Entry       inbox-1")
}

// The entry keeps the header fields, then its evidence, then the message,
// recorded hint and the read and resolution receipts.
func TestInboxEntryRowOrder(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, entry: f.item.ID, panel: inboxEntry})
	m.height = 40
	text := visible(m)
	at := -1
	for _, want := range []string{"Entry ", "Kind ", "Project ", "Task ", "Created ", "Source ", "Evidence", "› evidence/2",
		"Message", "Findings message", "Recorded hint", "Never execute this hint", "Read ", "Resolution "} {
		next := strings.Index(text, want)
		if next <= at {
			t.Fatalf("%q out of order in %q", want, text)
		}
		at = next
	}
}

// Monitoring attempts listed after the selectable windows are reachable.
func TestMonitoringAttemptsBelowSelectionReachable(t *testing.T) {
	f := newInteractionFixture(t)
	jobs := []tracking.TADJob{{Due: fakeNow, Intent: fakeNow, State: tracking.TADSkipped, Revision: 1}}
	var attempts []tracking.TADAttempt
	for i := 1; i <= 20; i++ {
		attempts = append(attempts, tracking.TADAttempt{Window: 1, RunID: tracking.RunID(fmt.Sprintf("run-%02d", i)), Reason: "reason"})
	}
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision,
		Schedule: &tracking.TADSchedule{ID: "schedule", Jobs: jobs}, Attempts: attempts}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: monitoring})
	seen := false
	for _, k := range []rune{tea.KeyRight, tea.KeyDown, tea.KeyPgDown} {
		for range 100 {
			key(m, k, 0)
			if strings.Contains(visible(m), "run-20") {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatalf("last attempt run-20 never reachable; screen:\n%s", visible(m))
	}
	// Moving the selection brings it back on screen.
	key(m, tea.KeyUp, 0)
	contains(t, visible(m), "› Window 1 · skipped")
	// Scrolling past either end stops there, so one key moves the view back.
	for range 100 {
		key(m, tea.KeyPgDown, 0)
	}
	key(m, tea.KeyLeft, 0)
	contains(t, visible(m), "run-20")
	for range 100 {
		key(m, tea.KeyPgUp, 0)
	}
	key(m, tea.KeyRight, 0)
	if text := visible(m); strings.Contains(text, "Task        task-1") || !strings.Contains(text, "Schedule") {
		t.Fatalf("view did not stop at the top: %q", text)
	}
}

// After manual scrolling hides the selection, moving it scrolls only as far
// as needed to show it again.
func TestSelectionMoveAfterManualScrollShowsTheSelection(t *testing.T) {
	f := newInteractionFixture(t)
	jobs := make([]tracking.TADJob, 30)
	for i := range jobs {
		jobs[i] = tracking.TADJob{Due: fakeNow, Intent: fakeNow, State: tracking.TADSkipped, Revision: uint64(i + 1)}
	}
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision, Schedule: &tracking.TADSchedule{ID: "schedule", Jobs: jobs}}
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: monitoring})
	for range 40 {
		key(m, tea.KeyRight, 0)
	}
	if strings.Contains(visible(m), "Window 1 ") {
		t.Fatalf("manual scrolling did not move past the selection: %q", visible(m))
	}
	key(m, tea.KeyDown, 0)
	rows := detailScreen(m)
	// Below the breadcrumb, the five-row dispatch panel and the tabs.
	if !strings.HasPrefix(rows[7], "› Window 2 · skipped") {
		t.Fatalf("selection is not the first visible row: %q", rows)
	}
	// Moving within the visible range does not scroll.
	key(m, tea.KeyDown, 0)
	if rows := detailScreen(m); !strings.HasPrefix(rows[7], "  Window 2 · skipped") {
		t.Fatalf("view scrolled while the selection stayed visible: %q", rows)
	}
}

// Provider text shaped like SGR or OSC sequences never reaches the terminal
// as an escape sequence in inbox and detail views.
func TestDetailViewsNeverEmitInjectedEscapes(t *testing.T) {
	f := newInteractionFixture(t)
	f.item.Kind = tracking.InboxKind(injected)
	f.item.Message = injected
	f.item.ActionHint = injected
	f.value.Title = injected
	f.artifact.Title = injected
	f.comment.Body = injected
	f.item.Read = &tracking.InboxRead{Actor: injected, At: fakeNow}
	for _, at := range []detailLocation{
		{owner: owner, panel: inbox},
		{owner: owner, panel: inboxEntry, entry: f.item.ID},
		{owner: owner, task: f.value.ID, panel: summary},
		{owner: owner, task: f.value.ID, panel: comments},
		{owner: owner, task: f.value.ID, panel: artifacts},
		{owner: owner, task: f.value.ID, panel: versions, artifact: f.artifact},
	} {
		m := openFixture(t, f, at)
		m.saved.board.Name = injected
		assertNoInjectedEscapes(t, m.View().Content)
	}
	// The reviewed subject names the entry kind as plain text.
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Subject  Inbox inbox-1 · revision 3 ·  [31mevil")
	assertNoInjectedEscapes(t, m.View().Content)
}
