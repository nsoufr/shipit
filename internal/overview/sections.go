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

// sections are the collapsible Summary blocks in display order. Long
// relationship lists and an original report superseded by a different
// current description start collapsed; everything else starts expanded.
func (d *detailState) sections() []summarySection {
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
		relations.rows = []detailRow{fieldRow("Graph", graph.GraphRevision), fieldRow("Parent", taskList(parent)), fieldRow("Children", taskList(graph.ChildIDs)),
			fieldRow("Depends on", taskList(graph.DependencyIDs)), fieldRow("Dependents", taskList(graph.DependentIDs))}
	}
	if t.Split.ParentID != "" {
		relations.rows = append(relations.rows, fieldRow("Split from", fmt.Sprintf("%s · shared plan %s/%d", t.Split.ParentID, t.Split.SharedPlan.ArtifactID, t.Split.SharedPlan.Version)))
	}
	pr, _ := prSubject(t.PR)
	release := summarySection{name: "Release", hint: "· no linked PR", rows: []detailRow{fieldRow("PR", fmt.Sprintf("%s · head generation %d", pr, t.PRHeadRevision)),
		fieldRow("Plan", fmt.Sprintf("%s/%d · decision %d · Build decision %d", t.Plan.ArtifactID, t.Plan.Version, t.DecisionVersion, t.BuildDecisionVersion))}}
	if t.PR != (tracking.PRRevision{}) {
		release.hint = "· PR linked"
	}
	delivery := summarySection{name: "Delivery", hint: "· none", rows: d.deliveryRows()}
	if t.Delivery.State != "" {
		delivery.hint = "· " + string(t.Delivery.State)
	}
	report := summarySection{name: "Original report", rows: markdownRows(t.OriginalReport)}
	report.hint = lineCount(report.rows)
	list := []summarySection{relations, release, delivery, report}
	if t.Description != t.OriginalReport {
		description := summarySection{name: "Current description", rows: markdownRows(t.Description)}
		description.hint = lineCount(description.rows)
		list[3].folded = true
		list = append(list, description)
	}
	return list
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

// sectionRow is a section header: ▾ when expanded, ▸ when collapsed, the
// bold name and its faint hint when collapsed or counted. The selected
// header's marker is cyan.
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
	return detailRow{body: body, selected: selected}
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
