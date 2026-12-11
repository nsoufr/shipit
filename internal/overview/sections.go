package overview

import (
	"fmt"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// manyRelated is the number of related tasks above which Relationships
// starts collapsed.
const manyRelated = 8

// foldKey names one Summary section of one task. Folds are view state for
// the session only: they never reach the daemon.
type foldKey struct {
	owner   project.ID
	task    tracking.TaskID
	section string
}

// summarySection is one collapsible block of the task Summary below the
// always visible identity and status rows.
type summarySection struct {
	name string
	// hint is the count or one-line summary shown on a collapsed header,
	// and on every header of a counted section.
	hint    string
	counted bool
	rows    []detailRow
	// folded is the default before the operator toggles the section.
	folded bool
}

func lineCount(rows []detailRow) string {
	if len(rows) == 1 {
		return "(1 line)"
	}
	return fmt.Sprintf("(%d lines)", len(rows))
}

// sections are the collapsible Summary blocks in display order: the
// reports first, then relationships, release and delivery. Long
// relationship lists and an original report superseded by a different
// current description start collapsed; everything else starts expanded.
func (d *detailState) sections() []summarySection {
	t := d.data.task
	report := summarySection{name: "Original report", rows: markdownRows(t.OriginalReport)}
	report.hint = lineCount(report.rows)
	list := []summarySection{report}
	if t.Description != t.OriginalReport {
		description := summarySection{name: "Current description", rows: markdownRows(t.Description)}
		description.hint = lineCount(description.rows)
		list[0].folded = true
		list = append(list, description)
	}
	return append(list, d.relationships(), d.release(), d.delivery())
}

// relationships shows the first eight characters of the graph revision and
// collapses to one row without a parent, children, dependencies or
// dependents.
func (d *detailState) relationships() summarySection {
	t := d.data.task
	relations := summarySection{name: "Relationships", hint: "(unavailable)", counted: true, rows: []detailRow{textRow("Relationship evidence unavailable")}}
	if d.graphReady() {
		graph := d.data.graph
		parent := []tracking.TaskID{}
		if graph.ParentID != "" {
			parent = append(parent, graph.ParentID)
		}
		related := len(parent) + len(graph.ChildIDs) + len(graph.DependencyIDs) + len(graph.DependentIDs)
		relations.hint, relations.folded = fmt.Sprintf("(%d)", related), related > manyRelated
		relations.rows = []detailRow{textRow("none · graph " + shortText(graph.GraphRevision))}
		if related > 0 {
			relations.rows = []detailRow{fieldRow("Graph", shortText(graph.GraphRevision)), fieldRow("Parent", taskList(parent)), fieldRow("Children", taskList(graph.ChildIDs)),
				fieldRow("Depends on", taskList(graph.DependencyIDs)), fieldRow("Dependents", taskList(graph.DependentIDs))}
		}
	}
	if t.Split.ParentID != "" {
		origin := string(t.Split.ParentID)
		if t.Split.SharedPlan != (tracking.PlanVersion{}) {
			origin += fmt.Sprintf(" · shared plan %s/%d", t.Split.SharedPlan.ArtifactID, t.Split.SharedPlan.Version)
		}
		relations.rows = append(relations.rows, fieldRow("Split from", origin))
	}
	return relations
}

// release says none instead of zero values and shows head generation,
// decision and Build decision numbers only when they are recorded.
func (d *detailState) release() summarySection {
	t := d.data.task
	pr, hint := "none", "· no linked PR"
	if t.PR != (tracking.PRRevision{}) {
		pr, _ = prSubject(t.PR)
		hint = "· PR linked"
		if t.PRHeadRevision > 0 {
			pr += fmt.Sprintf(" · head generation %d", t.PRHeadRevision)
		}
	}
	plan := "none released"
	if t.Plan.ArtifactID != "" {
		plan = fmt.Sprintf("%s/%d", t.Plan.ArtifactID, t.Plan.Version)
	}
	if t.DecisionVersion > 0 {
		plan += fmt.Sprintf(" · decision %d", t.DecisionVersion)
	}
	if t.BuildDecisionVersion > 0 {
		plan += fmt.Sprintf(" · Build decision %d", t.BuildDecisionVersion)
	}
	return summarySection{name: "Release", hint: hint, rows: []detailRow{fieldRow("PR", pr), fieldRow("Plan", plan)}}
}

func (d *detailState) delivery() summarySection {
	delivery := summarySection{name: "Delivery", hint: "· none", rows: d.deliveryRows()}
	if state := d.data.task.Delivery.State; state != "" {
		delivery.hint = "· " + string(state)
	}
	return delivery
}

func (d *detailState) deliveryRows() []detailRow {
	delivery := d.data.task.Delivery
	var rows []detailRow
	switch {
	case delivery.State == "":
		rows = append(rows, textRow("No recorded delivery evidence"))
	case delivery.Aggregate:
		rows = append(rows, fieldRow("State", fmt.Sprintf("Aggregate delivery · %s", delivery.State)), fieldRow("Observed", d.when(delivery.ObservedAt)))
	default:
		rows = append(rows, fieldRow("State", string(delivery.State)), fieldRow("Deployment", fmt.Sprintf("%s · revision %s · attempt %s", safe(delivery.DeploymentID), delivery.Revision, delivery.Attempt)),
			fieldRow("Actual", d.when(delivery.ActualAt)),
			fieldRow("Observed", d.when(delivery.ObservedAt)), fieldRow("Time source", safe(delivery.TimeSource)))
	}
	if delivery.Reason != "" || delivery.Evidence != "" {
		rows = append(rows, fieldRow("Reason", evidenceText(delivery.Reason)), fieldRow("Evidence", evidenceText(delivery.Evidence)))
	}
	return rows
}

func (d *detailState) folded(s summarySection) bool {
	if folded, ok := d.folds[foldKey{d.owner, d.task, s.name}]; ok {
		return folded
	}
	return s.folded
}

// sectionRow is a ruled section header: ▾ when expanded, ▸ when collapsed,
// the bold name, its faint hint when collapsed or counted, and a faint rule
// to the edge like the board's status headers. The selected header's
// marker is cyan.
func (d *detailState) sectionRow(s summarySection, selected bool) detailRow {
	marker := "▾"
	if d.folded(s) {
		marker = "▸"
	}
	mark := paint(marker, sgrFaint)
	if selected {
		mark = paint(marker, sgrBold, sgrCyan)
	}
	body := mark + " " + paint(s.name, sgrBold)
	if s.counted || d.folded(s) {
		body += " " + paint(s.hint, sgrFaint)
	}
	return detailRow{body: body, selected: selected, ruled: true}
}

// foldSection toggles the selected section with Space or Enter, and
// expands (+) or collapses (-) every section. The view keeps its position
// on screen and then follows the selected header.
func (m *Model) foldSection(key string) {
	d := m.detail()
	list := d.sections()
	_, d.scroll, _ = m.detailFrame(d)
	d.free = false
	switch key {
	case "+", "-":
		for _, s := range list {
			d.folds[foldKey{d.owner, d.task, s.name}] = key == "-"
		}
	default:
		if d.index >= 0 && d.index < len(list) {
			s := list[d.index]
			d.folds[foldKey{d.owner, d.task, s.name}] = !d.folded(s)
		}
	}
}
