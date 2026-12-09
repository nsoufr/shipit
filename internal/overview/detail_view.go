package overview

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

// labelWidth is the left column of aligned label/value rows.
const labelWidth = 12

// detailRow is one logical detail line. Its prefix keeps a fixed visible width and
// continuation lines are indented beneath it. Selected rows anchor scrolling.
// Prose rows wrap at words within proseWidth columns; other rows keep exact
// hard wrapping at the full width. A ruled row is a section heading drawn
// like the board's status headers, with a faint rule to the edge.
type detailRow struct {
	prefix   string
	body     string
	selected bool
	prose    bool
	ruled    bool
}

// proseWidth bounds the line length of evidence prose on wide terminals.
const proseWidth = 100

func textRow(s string) detailRow { return detailRow{body: s} }

// proseRow is recorded text that reads as sentences: reports, comments,
// previews and inbox messages. IDs and subjects stay in exact rows.
func proseRow(s string) detailRow { return detailRow{body: s, prose: true} }

func headingRow(s string) detailRow { return detailRow{body: paint(s, sgrBold)} }

// sectionRows separates a Summary section with a blank line and a ruled
// heading.
func sectionRows(name string) []detailRow {
	return []detailRow{textRow(""), {body: name, ruled: true}}
}

func fieldRow(label, value string) detailRow {
	return detailRow{prefix: paint(fmt.Sprintf("%-*s", labelWidth, label), sgrFaint), body: value}
}

func nestedRow(r detailRow) detailRow {
	r.prefix = "  " + r.prefix
	return r
}

func recordRow(selected bool, body string) detailRow {
	return detailRow{prefix: selectionMark(selected), body: body, selected: selected}
}

func selectionMark(selected bool) string {
	if selected {
		return paint("›", sgrBold, sgrCyan) + " "
	}
	return "  "
}

// layout wraps rows to the width and reports the line span of the selection.
func layoutRows(rows []detailRow, width int) (lines []string, first, last int) {
	first, last = -1, -1
	for _, r := range rows {
		indent := ansi.StringWidth(r.prefix)
		limit := max(1, width-indent)
		var wrapped string
		switch {
		case r.ruled:
			wrapped = paint(r.body, sgrBold) + paint(" "+strings.Repeat("─", max(0, limit-ansi.StringWidth(r.body)-1)), sgrFaint)
		case r.prose:
			wrapped = ansi.Wrap(r.body, min(limit, proseWidth), "")
		default:
			wrapped = ansi.Hardwrap(r.body, limit, true)
		}
		parts := balance(strings.Split(wrapped, "\n"))
		if r.selected && first < 0 {
			first = len(lines)
		}
		for i, part := range parts {
			lead := r.prefix
			if i > 0 {
				lead = strings.Repeat(" ", indent)
			}
			lines = append(lines, lead+part)
		}
		if r.selected {
			last = len(lines) - 1
		}
	}
	return lines, first, last
}

// balance closes every style at the end of its line and reopens it on the
// next one, so a wrapped styled span never bleeds into neighbouring rows.
func balance(lines []string) []string {
	active := ""
	for i, line := range lines {
		if line == "" {
			continue
		}
		open := active
		for rest := line; ; {
			start := strings.Index(rest, "\x1b[")
			if start < 0 {
				break
			}
			end := strings.IndexByte(rest[start:], 'm')
			active = rest[start : start+end+1]
			if active == "\x1b[m" {
				active = ""
			}
			rest = rest[start+end+1:]
		}
		line = open + line
		if active != "" {
			line += "\x1b[m"
		}
		lines[i] = line
	}
	return lines
}

// keyHint is one pinned key hint: a bold key and its faint label.
type keyHint struct{ key, label string }

func detailHints(hints ...keyHint) string {
	parts := make([]string, len(hints))
	for i, hint := range hints {
		parts[i] = paint(hint.key, sgrBold) + " " + paint(hint.label, sgrFaint)
	}
	return strings.Join(parts, "  ")
}

func (m *Model) breadcrumb(d *detailState) string {
	crumbs := []string{"Shipit"}
	switch d.panel {
	case inbox:
		crumbs = append(crumbs, "Inbox")
	case inboxEntry:
		crumbs = append(crumbs, "Inbox", safe(string(d.data.entry.Kind)))
	default:
		crumbs = append(crumbs, m.boardName(d), safe(d.data.task.Title))
		switch d.panel {
		case versions:
			crumbs = append(crumbs, "Artifact versions")
		case preview:
			title := d.data.artifact.Title
			if title == "" {
				title = d.artifact.Title
			}
			crumbs = append(crumbs, safe(title))
		}
	}
	var shown []string
	for _, crumb := range crumbs {
		if crumb != "" {
			shown = append(shown, crumb)
		}
	}
	return paint(ansi.Truncate(strings.Join(shown, " / "), m.width, "…"), sgrBold)
}

// boardName is the displayed project name when the board snapshot belongs to
// the detail's project, and empty otherwise.
func (m *Model) boardName(d *detailState) string {
	if board := m.saved.board; m.hasData && board.ProjectID == d.owner {
		return safe(board.Name)
	}
	return ""
}

func (d *detailState) tabs() string {
	if d.panel > native {
		return ""
	}
	tabs := make([]string, len(detailTabs))
	for i, name := range detailTabs {
		tabs[i] = paint(" "+name+" ", sgrFaint)
		if panel(i) == d.panel {
			tabs[i] = paint(" "+name+" ", sgrReverse, sgrBold)
		}
	}
	return strings.Join(tabs, " ")
}

func (d *detailState) hints() string {
	if c := d.confirmation; c != nil {
		switch {
		case !c.chosen:
			return detailHints(keyHint{"?", "keys"}, keyHint{"↑↓", "select"}, keyHint{"⏎", "review"}, keyHint{"esc", "cancel"})
		case len(c.values) < len(c.inputs):
			// Typed characters belong to the input, so ? is not a key here.
			return detailHints(keyHint{"↑↓", "scroll"}, keyHint{"esc", "cancel"})
		default:
			return detailHints(keyHint{"?", "keys"}, keyHint{"↑↓", "scroll"}, keyHint{"esc", "cancel"})
		}
	}
	switch d.panel {
	case inbox:
		return detailHints(keyHint{"?", "keys"}, keyHint{"⏎", "read"}, keyHint{"esc", "board"}, keyHint{"q", "quit"})
	case inboxEntry:
		return detailHints(keyHint{"?", "keys"}, keyHint{"⏎", "preview"}, keyHint{"t", "task"}, keyHint{"a", "actions"}, keyHint{"esc", "back"})
	case versions:
		return detailHints(keyHint{"?", "keys"}, keyHint{"↑↓", "select"}, keyHint{"⏎", "preview"}, keyHint{"esc", "back"})
	case preview:
		return detailHints(keyHint{"?", "keys"}, keyHint{"↑↓", "scroll"}, keyHint{"a", "actions"}, keyHint{"esc", "back"})
	case artifacts:
		return detailHints(keyHint{"?", "keys"}, keyHint{"tab", "view"}, keyHint{"⏎", "preview"}, keyHint{"v", "versions"}, keyHint{"a", "actions"}, keyHint{"esc", "back"})
	case monitoring:
		return detailHints(keyHint{"?", "keys"}, keyHint{"tab", "view"}, keyHint{"e", "report"}, keyHint{"a", "actions"}, keyHint{"esc", "back"})
	default:
		return detailHints(keyHint{"?", "keys"}, keyHint{"tab", "view"}, keyHint{"a", "actions"}, keyHint{"esc", "back"})
	}
}

func (m *Model) detailView() []string {
	d := m.detail()
	lines := []string{m.breadcrumb(d), d.tabs()}
	if d.output != "" {
		lines = append(lines, d.output)
	}
	body, start, space := m.detailFrame(d)
	body = body[start:min(len(body), start+space)]
	for len(body) < space {
		body = append(body, "")
	}
	lines = append(append(lines, body...), d.hints())
	// Truncation keeps escape sequences, so cut lines still reset their style.
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, "")
	}
	return lines
}

// detailFrame lays out the detail body and returns its first visible line and
// the number of body rows. Scrolling stops once the last line is on screen.
// Unless the operator scrolled since the selection last moved, the view moves
// only as far as needed to show the selected record; its first line wins
// when the record is taller than the space.
func (m *Model) detailFrame(d *detailState) (body []string, start, space int) {
	header := 2
	if d.output != "" {
		header++
	}
	space = max(1, m.height-header-1)
	start, first, last, follow := d.scroll, -1, -1, !d.free
	switch {
	case d.busy || d.loading:
		body = []string{"Loading current evidence…"}
	case d.data.err != nil:
		body = []string{evidenceError(d.data.err)}
	case d.confirmation != nil:
		body, first, last = d.confirmation.lines(m.width)
		start, follow = d.confirmation.scroll, true
	default:
		rows := d.contents(m.boardName(d))
		if d.data.next != "" {
			rows = append(rows, textRow(paint("More records on PgDn", sgrFaint)))
		}
		body, first, last = layoutRows(rows, m.width)
	}
	start = clamp(start, 0, max(0, len(body)-space))
	if follow && first >= 0 {
		start = min(max(start, last-space+1), first)
	}
	return body, start, space
}

// scrollDetail moves the view from where it is on screen and stops at
// either end, so the selection no longer pulls the view back.
func (m *Model) scrollDetail(key string, step int) {
	d := m.detail()
	body, start, space := m.detailFrame(d)
	d.scroll, d.free = clamp(scrollBy(start, key, step), 0, max(0, len(body)-space)), true
}

// selectDetail moves the selection and lets the view follow it from the
// position currently on screen.
func (m *Model) selectDetail(key string) {
	d := m.detail()
	_, d.scroll, _ = m.detailFrame(d)
	d.index, d.free = move(d.index, d.itemCount(), key), false
}

func evidenceError(err error) string {
	switch {
	case errors.Is(err, daemon.ErrUnavailable):
		return "Daemon disconnected. Press r to reload."
	case errors.Is(err, tracking.ErrConflict), errors.Is(err, tracking.ErrNotFound):
		return "Evidence changed or was removed. Press r to reload."
	default:
		return "Evidence unavailable or unverified. Press r to reload."
	}
}

// stamp is the exact UTC time used in decision subjects and preview provenance.
func stamp(at time.Time) string {
	if at.IsZero() {
		return "unknown"
	}
	return at.UTC().Format(time.RFC3339Nano)
}

// when is the display time: UTC seconds and age relative to the detail clock.
func (d *detailState) when(at time.Time) string {
	if at.IsZero() {
		return "unknown"
	}
	age := d.now().Sub(at)
	future := age < 0
	if future {
		age = -age
	}
	var short string
	switch {
	case age < time.Minute:
		short = fmt.Sprintf("%ds", age/time.Second)
	case age < time.Hour:
		short = fmt.Sprintf("%dm", age/time.Minute)
	case age < 24*time.Hour:
		short = fmt.Sprintf("%dh", age/time.Hour)
	default:
		short = fmt.Sprintf("%dd", age/(24*time.Hour))
	}
	relative := short + " ago"
	if future {
		relative = "in " + short
	}
	return at.UTC().Format("2006-01-02 15:04:05Z") + " (" + relative + ")"
}

// Keep report line breaks while removing terminal-control and bidi-formatting
// characters. Provider text can supply content, never terminal directives.
func evidenceText(s string) string {
	var clean strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
		case r == '\t', unicode.IsControl(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			r = ' '
		case unicode.Is(unicode.Cf, r) && r != '‍' && r != '‌':
			continue
		}
		if clean.Len()+utf8.RuneLen(r) > previewLimit {
			clean.WriteString("\n[Text truncated]")
			break
		}
		clean.WriteRune(r)
	}
	return clean.String()
}

// provenanceText names the recorded source, author and reference, omitting
// parts that were not recorded.
func provenanceText(p tracking.Provenance) string {
	var parts []string
	if p.Source != "" {
		parts = append(parts, string(p.Source))
	}
	if p.Author != "" {
		parts = append(parts, "author "+safe(p.Author))
	}
	if p.Reference != "" {
		parts = append(parts, "reference "+safe(p.Reference))
	}
	if len(parts) == 0 {
		return "unknown source"
	}
	return strings.Join(parts, " · ")
}

func (d *detailState) recorded(p tracking.Provenance, at time.Time) detailRow {
	return fieldRow("Recorded", d.when(at)+" · "+provenanceText(p))
}

func (d *detailState) contents(boardName string) []detailRow {
	switch d.panel {
	case inbox:
		return d.inboxRows()
	case inboxEntry:
		return d.entryRows()
	case summary:
		return d.taskRows(boardName)
	case monitoring:
		return d.monitoringRows()
	case native:
		return d.nativeRows()
	case preview:
		item := d.data.artifact
		integrity := fmt.Sprintf("Verified preview · %d bytes · SHA-256 %s", item.Size, item.SHA256)
		if item.Size > previewLimit {
			integrity = fmt.Sprintf("Metadata only · %d bytes · recorded SHA-256 %s", item.Size, item.SHA256)
		}
		return []detailRow{fieldRow("Artifact", fmt.Sprintf("%s · %s/%d", safe(item.Title), item.ID, item.Version)),
			fieldRow("Provenance", provenanceText(item.Provenance)+" · "+stamp(item.RecordedAt)), fieldRow("Integrity", integrity),
			textRow(""), proseRow(evidenceText(d.data.body))}
	default:
		return d.historyRows()
	}
}

func (d *detailState) inboxRows() []detailRow {
	if len(d.data.inbox) == 0 {
		return []detailRow{textRow("No inbox entries on this page")}
	}
	var rows []detailRow
	for i, entry := range d.data.inbox {
		dot, message := paint("●", sgrCyan), paint(safe(entry.Message), sgrBold)
		if entry.Read != nil {
			dot, message = paint("○", sgrFaint), safe(entry.Message)
		}
		state := safe(string(entry.Kind)) + " · open"
		if entry.Resolution != nil {
			state = fmt.Sprintf("%s · resolved · %s", safe(string(entry.Kind)), safe(string(entry.Resolution.Disposition)))
		}
		selected := i == d.index
		rows = append(rows, detailRow{prefix: selectionMark(selected) + dot + " ", body: message, selected: selected},
			detailRow{prefix: "    ", body: paint(state, sgrFaint), selected: selected})
	}
	return rows
}

func (d *detailState) entryRows() []detailRow {
	entry := d.data.entry
	read, resolution := "unread", "open"
	if entry.Read != nil {
		read = fmt.Sprintf("by %s · %s", safe(entry.Read.Actor), d.when(entry.Read.At))
	}
	if r := entry.Resolution; r != nil {
		resolution = fmt.Sprintf("%s by %s · %s", safe(string(r.Disposition)), safe(r.Actor), d.when(r.At))
	}
	rows := []detailRow{fieldRow("Entry", fmt.Sprintf("%s · revision %d", entry.ID, entry.Revision)), fieldRow("Kind", safe(string(entry.Kind))),
		fieldRow("Project", string(entry.ProjectID)), fieldRow("Task", string(entry.TaskID)),
		fieldRow("Created", d.when(entry.CreatedAt)), fieldRow("Source", provenanceText(entry.Provenance))}
	if len(entry.Artifacts) != 0 {
		rows = append(rows, headingRow("Evidence"))
	}
	for i, item := range entry.Artifacts {
		rows = append(rows, recordRow(i == d.index, fmt.Sprintf("%s/%d", item.ID, item.Version)))
	}
	rows = append(rows, headingRow("Message"), proseRow(evidenceText(entry.Message)))
	if entry.ActionHint != "" {
		rows = append(rows, headingRow("Recorded hint"), proseRow(evidenceText(entry.ActionHint)))
	}
	rows = append(rows, fieldRow("Read", read), fieldRow("Resolution", resolution))
	if entry.Resolution != nil && entry.Resolution.Note != "" {
		rows = append(rows, fieldRow("Note", evidenceText(entry.Resolution.Note)))
	}
	return rows
}

func prSubject(pr tracking.PRRevision) (string, bool) {
	if len(pr.Identity)+len(pr.Revision) > 1024 {
		return "PR subject exceeds the overview display limit. Please inspect it with the task CLI.", false
	}
	if pr == (tracking.PRRevision{}) {
		return "No linked PR", true
	}
	// Quote complete identifiers so invisible Unicode formatting remains
	// inspectable without changing the subject sent to the daemon.
	return fmt.Sprintf("PR %+q · head %+q", pr.Identity, pr.Revision), true
}

func taskList(list []tracking.TaskID) string {
	if len(list) == 0 {
		return "none"
	}
	parts := make([]string, len(list))
	for i, id := range list {
		parts[i] = string(id)
	}
	return strings.Join(parts, ", ")
}

// taskRows is the Summary: identity and state, the reports, then
// relationships, release and delivery evidence in ruled sections.
func (d *detailState) taskRows(boardName string) []detailRow {
	t := d.data.task
	rows := []detailRow{fieldRow("Task", fmt.Sprintf("%s · revision %d", t.ID, t.Revision)),
		fieldRow("Phase", phaseName(t.Phase)), fieldRow("Status", statusName(t.Status))}
	if d.releasable() {
		rows = append(rows, fieldRow("Next", "release a reviewed plan: Artifacts › ⏎ › a"))
	}
	projectID := shortText(string(t.ProjectID))
	if boardName != "" {
		projectID = boardName + " · " + projectID
	}
	rows = append(rows, fieldRow("Project", projectID))
	if t.ExternalReview {
		rows = append(rows, textRow("External PR review · QA decisions with PR source or recovery use shipit task retry-qa"))
	}
	if t.Stopped {
		rows = append(rows, textRow(paint("Task stopped", sgrRed)))
	}
	rows = append(append(rows, sectionRows("Original report")...), proseRow(evidenceText(t.OriginalReport)))
	if t.Description != t.OriginalReport {
		rows = append(append(rows, sectionRows("Current description")...), proseRow(evidenceText(t.Description)))
	}
	rows = append(rows, sectionRows("Relationships")...)
	graph := d.data.graph
	switch {
	case !d.graphReady():
		rows = append(rows, textRow("Relationship evidence unavailable"))
	case graph.ParentID == "" && len(graph.ChildIDs)+len(graph.DependencyIDs)+len(graph.DependentIDs) == 0:
		rows = append(rows, textRow("none · graph "+shortText(graph.GraphRevision)))
	default:
		parent := []tracking.TaskID{}
		if graph.ParentID != "" {
			parent = append(parent, graph.ParentID)
		}
		rows = append(rows, fieldRow("Graph", shortText(graph.GraphRevision)), fieldRow("Parent", taskList(parent)), fieldRow("Children", taskList(graph.ChildIDs)),
			fieldRow("Depends on", taskList(graph.DependencyIDs)), fieldRow("Dependents", taskList(graph.DependentIDs)))
	}
	if t.Split.ParentID != "" {
		rows = append(rows, fieldRow("Split from", fmt.Sprintf("%s · shared plan %s/%d", t.Split.ParentID, t.Split.SharedPlan.ArtifactID, t.Split.SharedPlan.Version)))
	}
	pr := "none"
	if t.PR != (tracking.PRRevision{}) {
		pr, _ = prSubject(t.PR)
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
	rows = append(append(rows, sectionRows("Release")...), fieldRow("PR", pr), fieldRow("Plan", plan))
	rows = append(rows, sectionRows("Delivery")...)
	delivery := t.Delivery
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

// phaseName is the board's tab name of a phase, or the recorded value.
func phaseName(phase tracking.Phase) string {
	if i := slices.Index(phases, phase); i >= 0 {
		return phaseNames[i]
	}
	return safe(string(phase))
}

// statusName is the board's glyph and name of a status, or the recorded value.
func statusName(status tracking.Status) string {
	if i := slices.IndexFunc(boardStatuses, func(l statusLabel) bool { return l.status == status }); i >= 0 {
		return paint(boardStatuses[i].glyph, boardStatuses[i].style...) + " " + boardStatuses[i].name
	}
	return safe(string(status))
}

func (d *detailState) historyRows() []detailRow {
	rows := []detailRow{textRow(paint(fmt.Sprintf("Page %d", len(d.pages)+1), sgrFaint))}
	for i, item := range d.data.artifacts {
		rows = append(rows, recordRow(i == d.index, fmt.Sprintf("%s · %s/%d · %d bytes", safe(item.Title), item.ID, item.Version, item.Size)),
			nestedRow(d.recorded(item.Provenance, item.RecordedAt)))
	}
	for _, item := range d.data.comments {
		rows = append(rows, fieldRow("Comment", string(item.ID)), d.recorded(item.Provenance, item.RecordedAt), proseRow(evidenceText(item.Body)))
	}
	for _, item := range d.data.decisions {
		pr, _ := prSubject(item.PR)
		rows = append(rows, fieldRow("Decision", fmt.Sprintf("%d · %s · %s", item.Version, item.Action, safe(item.Actor))),
			fieldRow("Recorded", d.when(item.RecordedAt)),
			fieldRow("Reviewed", fmt.Sprintf("task revision %d · plan %s/%d · %s", item.ReviewedRevision, item.Plan.ArtifactID, item.Plan.Version, pr)))
		if item.Handoff != nil {
			rows = append(rows, fieldRow("Source", fmt.Sprintf("commit %s · graph %s", item.Handoff.SourceCommit, item.Handoff.GraphRevision)))
		}
		if item.PRSource != "" {
			rows = append(rows, fieldRow("PR source", item.PRSource))
		}
	}
	if len(rows) == 1 {
		rows = append(rows, textRow("No records on this page"))
	}
	return rows
}

func (d *detailState) monitoringRows() []detailRow {
	view := d.data.monitoring
	rows := []detailRow{fieldRow("Task", fmt.Sprintf("%s · revision %d · monitoring plan %d", view.TaskID, view.TaskRevision, view.PlanVersion))}
	if view.BlockedReason != "" {
		rows = append(rows, fieldRow("Blocked", evidenceText(view.BlockedReason)))
	}
	if view.Source.QAReport.ID != "" {
		rows = append(rows, fieldRow("QA source", fmt.Sprintf("%s · run %s · report %s/%d · e preview", view.Source.PRSource, view.Source.QARun, view.Source.QAReport.ID, view.Source.QAReport.Version)))
	}
	if view.ExecutionGap != "" {
		rows = append(rows, fieldRow("Gap", evidenceText(view.ExecutionGap)))
	}
	if s := view.Schedule; s != nil {
		rows = append(rows, headingRow("Schedule"), fieldRow("Schedule", fmt.Sprintf("%s · plan %d · deployment %s", s.ID, s.PlanVersion, safe(s.DeploymentID))),
			fieldRow("Anchor", fmt.Sprintf("%s · %s", d.when(s.Anchor), s.AnchorSource)))
		if source := s.Source; source.ReleaseDecision != 0 {
			rows = append(rows, fieldRow("Source", fmt.Sprintf("release %s/%d · decision %d", source.ReleasePlan.ArtifactID, source.ReleasePlan.Version, source.ReleaseDecision)))
		} else if source.PRSource != "" {
			rows = append(rows, fieldRow("Source", fmt.Sprintf("PR %s · QA run %s · report %s/%d", source.PRSource, source.QARun, source.QAReport.ID, source.QAReport.Version)))
		}
		for i, job := range s.Jobs {
			selected := i == d.index
			intent := nestedRow(fieldRow("Intent", fmt.Sprintf("%s · decision %d · inbox %s", d.when(job.Intent), job.Decision, job.Notice)))
			intent.selected = selected
			rows = append(rows, recordRow(selected, fmt.Sprintf("Window %d · %s · revision %d · due %s", i+1, job.State, job.Revision, d.when(job.Due))), intent)
		}
		for _, gap := range s.Gaps {
			rows = append(rows, fieldRow("Setup gap", evidenceText(gap)))
		}
		for _, a := range view.Attempts {
			rows = append(rows, fieldRow("Attempt", fmt.Sprintf("window %d · run %s · outcome %s · observed %s", a.Window, a.RunID, a.Outcome, d.when(a.ObservedAt))),
				nestedRow(fieldRow("Reason", evidenceText(a.Reason))))
			if a.Evidence != nil {
				rows = append(rows, nestedRow(fieldRow("Evidence", fmt.Sprintf("native %s/%d", a.Evidence.ID, a.Evidence.Version))))
			}
		}
	}
	return rows
}

func (d *detailState) nativeRows() []detailRow {
	status := d.data.native
	rows := []detailRow{fieldRow("Task", fmt.Sprintf("%s · revision %d", status.TaskID, d.data.task.Revision))}
	if last := status.Last; last != nil {
		rows = append(rows, fieldRow("Attempt", fmt.Sprintf("%s · %s · %s", last.AttemptID, last.Adapter, last.State)))
		if last.Held() {
			rows = append(rows, textRow("Native ownership is held. Inspect shipit session status."))
		}
	}
	rows = append(rows, headingRow("Verified runs"))
	for i, candidate := range status.Candidates {
		rows = append(rows, recordRow(i == d.index, "Run "+string(candidate)))
	}
	if len(status.Candidates) == 0 {
		rows = append(rows, textRow("No verified continuation with a ready workspace"))
	}
	if status.MoreCandidates {
		rows = append(rows, textRow("More runs are available through shipit session open --run-id."))
	}
	return rows
}

// confirmationWidth bounds the decision box on wide terminals.
const confirmationWidth = 66

// lines renders the action chooser or, once chosen, a box with the exact
// subject the daemon re-checks. The subject is wrapped, never truncated.
func (c *confirmation) lines(width int) ([]string, int, int) {
	if !c.chosen {
		rows := []detailRow{headingRow("Choose action")}
		if c.output != "" {
			rows = append(rows, textRow(c.output))
		}
		for index, item := range c.items {
			rows = append(rows, recordRow(index == c.index, item.label))
		}
		return layoutRows(rows, width)
	}
	item := c.items[c.index]
	outer := max(12, min(confirmationWidth, width))
	inner := outer - 4
	title := ansi.Truncate(item.label, outer-6, "…")
	styles := []sgr{sgrBold}
	if item.decision.Action == tracking.Stop || item.decision.Action == tracking.ReturnToShaping {
		styles = append(styles, sgrRed)
	}
	lines := []string{"┌─ " + paint(title, styles...) + " " + strings.Repeat("─", outer-5-ansi.StringWidth(title)) + "┐"}
	add := func(content string) {
		lines = append(lines, "│ "+content+strings.Repeat(" ", max(0, inner-ansi.StringWidth(content)))+" │")
	}
	labelled := func(label, value string) {
		for i, part := range strings.Split(ansi.Hardwrap(value, inner-9, true), "\n") {
			if i == 0 {
				add(paint(fmt.Sprintf("%-8s", label), sgrFaint) + " " + part)
			} else {
				add(strings.Repeat(" ", 9) + part)
			}
		}
	}
	// Prose wraps at words; typed input wraps exactly like the subject.
	plain := func(value string, wrap func(string, int) string, styles ...sgr) {
		for _, part := range balance(strings.Split(wrap(paint(value, styles...), inner), "\n")) {
			add(part)
		}
	}
	words := func(s string, limit int) string { return ansi.Wrap(s, limit, "") }
	exact := func(s string, limit int) string { return ansi.Hardwrap(s, limit, true) }
	labelled("Subject", item.subject)
	for i, value := range c.values {
		if value == "" {
			value = paint("(blank)", sgrFaint)
		}
		labelled(c.inputs[i].label, value)
	}
	collecting := len(c.values) < len(c.inputs)
	if collecting {
		plain(c.inputs[len(c.values)].prompt, words)
		plain("> "+c.text+"_", exact)
		if c.output != "" {
			plain(c.output, words, sgrYellow)
		}
	}
	labelled("Check", "the daemon re-checks this subject before it applies")
	add("")
	if collecting {
		add(paint("⏎", sgrBold) + " continue   " + paint("esc", sgrBold) + " cancel")
	} else {
		add(paint("y", sgrBold) + " confirm   " + paint("esc", sgrBold) + " cancel")
	}
	return append(lines, "└"+strings.Repeat("─", outer-2)+"┘"), -1, -1
}
