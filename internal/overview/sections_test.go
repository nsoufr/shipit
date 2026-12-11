package overview

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/tracking"
)

// headers are the visible Summary section headers, in order, without
// their rules.
func headers(m *Model) []string {
	var found []string
	for _, row := range detailScreen(m) {
		if strings.HasPrefix(row, "▾ ") || strings.HasPrefix(row, "▸ ") {
			found = append(found, strings.TrimRight(row, " ─"))
		}
	}
	return found
}

func tallSummary(t *testing.T, f *interactionFixture) *Model {
	t.Helper()
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.height = 60
	return m
}

func space(m *Model) tea.Cmd { return key(m, tea.KeySpace, 0) }

func TestSummarySectionsToggleWithSpaceAndEnter(t *testing.T) {
	f := newInteractionFixture(t)
	f.graph.ParentID, f.graph.ChildIDs, f.graph.DependentIDs = "parent-1", []tracking.TaskID{"child-1"}, []tracking.TaskID{"dep-2"}
	f.value.PR = tracking.PRRevision{Identity: "github.com/o/r/pull/7", Revision: "abc"}
	f.value.Delivery = tracking.DeliveryOutcome{State: tracking.DeliveryDeployed, DeploymentID: "prod-7"}
	f.value.OriginalReport = "first line\nsecond line\nthird line"
	m := tallSummary(t, f)
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint([]string{"▸ Original report (3 lines)", "▾ Current description",
		"▾ Relationships (3)", "▾ Release", "▾ Delivery"}))
	// The selected header's marker is cyan; the others are faint.
	view := m.View().Content
	contains(t, view, paint("▸", sgrBold, sgrCyan)+" "+paint("Original report", sgrBold)+" "+paint("(3 lines)", sgrFaint))
	contains(t, view, paint("▾", sgrFaint)+" "+paint("Relationships", sgrBold)+" "+paint("(3)", sgrFaint))
	contains(t, view, paint("▾", sgrFaint)+" "+paint("Release", sgrBold))
	assertOnlyStyles(t, view)

	// The original report starts collapsed beside a different description;
	// Space expands the selected section.
	if strings.Contains(visible(m), "second line") {
		t.Fatal("superseded original report is expanded by default")
	}
	space(m)
	contains(t, visible(m), "▾ Original report")
	contains(t, visible(m), "second line")
	// Down moves between headers and Enter toggles like Space.
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "▸ Current description (1 line)")
	if strings.Contains(visible(m), "Changed scope") {
		t.Fatal("collapsed description still visible")
	}

	// Space folds the selected section to its header and back.
	key(m, tea.KeyDown, 0)
	space(m)
	text := visible(m)
	contains(t, text, "▸ Relationships (3)")
	for _, gone := range []string{"Parent      parent-1", "Children    child-1", "Graph       "} {
		if strings.Contains(text, gone) {
			t.Fatalf("collapsed Relationships still shows %q", gone)
		}
	}
	contains(t, text, "Task        task-1 · revision 4")
	space(m)
	contains(t, visible(m), "Children    child-1")

	// Collapsed headers carry a one-line hint.
	for _, c := range []struct{ header, hidden string }{
		{"▸ Release · PR linked", "head generation"},
		{"▸ Delivery · deployed", "prod-7"},
	} {
		key(m, tea.KeyDown, 0)
		key(m, tea.KeyEnter, 0)
		contains(t, visible(m), c.header)
		if strings.Contains(visible(m), c.hidden) {
			t.Fatalf("%s still shows %q", c.header, c.hidden)
		}
	}
	// Down stops on the last header.
	key(m, tea.KeyDown, 0)
	equal(t, m.detail().index, 4)
	if cmd := key(m, tea.KeyEnter, 0); cmd != nil || len(m.details) != 1 {
		t.Fatal("Enter on a Summary header opened a view")
	}
}

func TestSummarySectionDefaultsAndHints(t *testing.T) {
	f := newInteractionFixture(t)
	for i := range manyRelated {
		f.graph.ChildIDs = append(f.graph.ChildIDs, tracking.TaskID(fmt.Sprintf("child-%d", i)))
	}
	m := tallSummary(t, f)
	// Up to eight related tasks stay expanded.
	contains(t, visible(m), "▾ Relationships (8)")

	f.graph.DependencyIDs = []tracking.TaskID{"dep-1"}
	f.value.Description = f.value.OriginalReport
	m = tallSummary(t, f)
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint([]string{"▾ Original report", "▸ Relationships (9)", "▾ Release", "▾ Delivery"}))
	contains(t, visible(m), "Original report text")
	if strings.Contains(visible(m), "child-0") {
		t.Fatal("a long relationship list is expanded by default")
	}

	// Unavailable relationships say so on the header, collapsed or not.
	f.graphErr = fmt.Errorf("unverified")
	f.value.Split = tracking.SplitOrigin{ParentID: "origin", SharedPlan: tracking.PlanVersion{ArtifactID: "plan", Version: 2}}
	m = tallSummary(t, f)
	contains(t, visible(m), "▾ Relationships (unavailable)")
	contains(t, visible(m), "Split from  origin · shared plan plan/2")
	key(m, tea.KeyDown, 0)
	space(m)
	contains(t, visible(m), "▸ Relationships (unavailable)")
	if strings.Contains(visible(m), "Split from") {
		t.Fatal("collapsed Relationships still shows the split origin")
	}
	// Collapsed text sections count their rendered lines.
	m.detail().index = 0
	space(m)
	contains(t, visible(m), "▸ Original report (1 line)")
	f.value.Delivery = tracking.DeliveryOutcome{}
	key(m, '-', 0)
	contains(t, visible(m), "▸ Delivery · none")
	contains(t, visible(m), "▸ Release · no linked PR")
}

func TestExpandAndCollapseEverySection(t *testing.T) {
	f := newInteractionFixture(t)
	m := tallSummary(t, f)
	key(m, '-', 0)
	for _, h := range headers(m) {
		if !strings.HasPrefix(h, "▸ ") {
			t.Fatalf("- left %q expanded", h)
		}
	}
	// The identity and status rows stay visible.
	for _, want := range []string{"Task        task-1", "Phase       Shaping", "Status      ◆ Waiting for user"} {
		contains(t, visible(m), want)
	}
	key(m, '+', 0)
	for _, h := range headers(m) {
		if !strings.HasPrefix(h, "▾ ") {
			t.Fatalf("+ left %q collapsed", h)
		}
	}
	contains(t, visible(m), "Original report text")
}

func TestSummaryFoldsPersistPerTaskForTheSession(t *testing.T) {
	f := newInteractionFixture(t)
	m := tallSummary(t, f)
	space(m) // expand Original report
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	space(m) // collapse Relationships
	want := []string{"▾ Original report", "▾ Current description", "▸ Relationships (0)", "▾ Release", "▾ Delivery"}
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint(want))

	// A refresh keeps the folds and the selected header by name.
	apply(m, key(m, 'r', 0))
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint(want))
	equal(t, m.detail().index, 2)
	// Other tabs and a reopened view of the same task keep them too.
	apply(m, key(m, tea.KeyTab, 0))
	apply(m, key(m, tea.KeyTab, 0|tea.ModShift))
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint(want))
	key(m, tea.KeyEscape, 0)
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint(want))

	// Another task starts from the defaults.
	f.value.ID = "task-2"
	key(m, tea.KeyEscape, 0)
	apply(m, m.openDetail(detailLocation{owner: owner, task: "task-2"}))
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint([]string{"▸ Original report (1 line)", "▾ Current description", "▾ Relationships (0)", "▾ Release", "▾ Delivery"}))

	// A refresh that removes the selected section leaves no selection until
	// the cursor moves.
	f.value.ID = "task-1"
	key(m, tea.KeyEscape, 0)
	apply(m, m.openDetail(detailLocation{owner: owner, task: "task-1"}))
	key(m, tea.KeyDown, 0) // select Current description
	f.value.Description = f.value.OriginalReport
	apply(m, key(m, 'r', 0))
	equal(t, m.detail().index, -1)
	space(m) // nothing selected: no section changes
	equal(t, fmt.Sprint(headers(m)), fmt.Sprint([]string{"▾ Original report", "▸ Relationships (0)", "▾ Release", "▾ Delivery"}))
	key(m, tea.KeyDown, 0)
	equal(t, m.detail().index, 0)
}

// Folding keeps the view inside the content: after scrolling to the end of
// a tall description, collapsing everything clamps the view to the top.
func TestFoldingKeepsTheScrollPositionValid(t *testing.T) {
	f := newInteractionFixture(t)
	var b strings.Builder
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&b, "- item %02d\n", i)
	}
	f.value.Description = b.String()
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	for range 100 {
		key(m, tea.KeyPgDown, 0)
	}
	contains(t, visible(m), "• item 80")
	key(m, '-', 0)
	rows := detailScreen(m)
	equal(t, len(rows), 24)
	contains(t, visible(m), "Task        task-1")
	contains(t, visible(m), "▸ Current description (80 lines)")
	equal(t, rows[23], "s run skill  c prompt  ? keys  tab view  ↑↓ section  space fold  a workflow actions  esc back")
	_, start, _ := m.detailFrame(m.detail())
	equal(t, start, 0)

	// Expanding the selected long section shows its header first. It is
	// the second section, after the original report.
	for range 4 {
		key(m, tea.KeyUp, 0)
	}
	key(m, tea.KeyDown, 0)
	space(m)
	rows = detailScreen(m)
	at := slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, "▾ Current description ─") })
	if at < 0 {
		t.Fatalf("expanded header scrolled away: %q", rows)
	}
	contains(t, rows[at+1], "• item 01")
	// Scrolling with arrows and pages still reaches the last item.
	for range 100 {
		key(m, tea.KeyRight, 0)
	}
	contains(t, visible(m), "• item 80")
}

// Fold keys never take over the action row, the action menu, prompt input
// or other panels.
func TestFoldKeysDoNotConflict(t *testing.T) {
	f := newInteractionFixture(t)
	m := tallSummary(t, f)
	// The action row still dispatches.
	key(m, 'c', 0)
	c := m.detail().confirmation
	if c == nil || !c.chosen {
		t.Fatal("c did not open the custom prompt")
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	_, _ = m.Update(tea.KeyPressMsg{Code: '+', Text: "+"})
	_, _ = m.Update(tea.KeyPressMsg{Code: '-', Text: "-"})
	equal(t, c.text, " +-")
	if len(m.folds) != 0 {
		t.Fatalf("prompt input changed folds: %v", m.folds)
	}
	key(m, tea.KeyEscape, 0)
	// a opens the action menu, where Enter reviews an action.
	key(m, 'a', 0)
	if c := m.detail().confirmation; c == nil || c.chosen {
		t.Fatal("a did not open the action menu")
	}
	key(m, tea.KeySpace, 0)
	if len(m.folds) != 0 {
		t.Fatal("Space folded a section behind the action menu")
	}
	key(m, tea.KeyEscape, 0)
	// While a task loads and on other panels the fold keys do nothing.
	m.detail().loading = true
	space(m)
	key(m, tea.KeyEnter, 0)
	if len(m.folds) != 0 {
		t.Fatal("fold keys acted before the task loaded")
	}
	m.detail().loading = false
	apply(m, key(m, tea.KeyTab, 0))
	space(m)
	key(m, '-', 0)
	if len(m.folds) != 0 {
		t.Fatal("fold keys acted on the Comments panel")
	}
}

func TestSummaryKeepsAggregateDeliveryAndGenericSplitProvenance(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Split = tracking.SplitOrigin{ParentID: "original-parent"}
	f.value.Delivery = tracking.DeliveryOutcome{State: tracking.DeliveryDeployed, Aggregate: true}
	m := tallSummary(t, f)
	text := visible(m)
	contains(t, text, "Split from  original-parent")
	contains(t, text, "Aggregate delivery · deployed")
	if strings.Contains(text, "shared plan") {
		t.Fatalf("generic split displayed nonexistent plan provenance: %s", text)
	}
}
