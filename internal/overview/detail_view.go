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
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// labelWidth is the left column of aligned label/value rows.
const labelWidth = 12

// detailRow is one logical detail line. Its prefix keeps a fixed visible width and
// continuation lines are indented beneath it. Selected rows anchor scrolling.
type detailRow struct {
	prefix       string
	body         string
	selected     bool
	continuation int
	// words wraps prose at word boundaries within proseWidth columns;
	// other rows wrap exactly at the full width.
	words bool
	// rule draws a faint horizontal line across the remaining width.
	rule bool
	// ruled draws the body as a section heading followed by a faint rule to
	// the edge, like the board's status headers.
	ruled bool
	// tail is the identity that follows the body, such as a short ID and a
	// revision: dim after the body when both fit the row, else on a dim row
	// under the body.
	tail string
}

// proseWidth bounds the line length of evidence prose on wide terminals.
const proseWidth = 100

func textRow(s string) detailRow { return detailRow{body: s} }

// namedRow is an aligned row whose value is a name, wrapped at words, with
// its identity dim after it. Without a name the identity is the value.
func namedRow(label, name, tail string) detailRow {
	if name == "" {
		return fieldRow(label, tail)
	}
	r := fieldRow(label, name)
	r.words, r.tail = true, tail
	return r
}

// proseRow is recorded text that reads as sentences: reports, comments,
// previews and inbox messages. IDs and subjects stay in exact rows.
func proseRow(s string) detailRow { return detailRow{body: s, words: true} }

func headingRow(s string) detailRow { return detailRow{body: paint(s, sgrBold)} }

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
		limit := max(1, width-max(indent, r.continuation))
		body, below := r.body, ""
		if r.tail != "" {
			fit := limit
			if r.words {
				fit = min(limit, proseWidth)
			}
			if ansi.StringWidth(body)+3+ansi.StringWidth(r.tail) <= fit {
				body += paint(" · "+r.tail, sgrFaint)
			} else {
				below = paint(r.tail, sgrFaint)
			}
		}
		wrapped := ansi.Hardwrap(body, limit, true)
		switch {
		case r.rule:
			wrapped = paint(strings.Repeat("─", limit), sgrFaint)
		case r.ruled:
			wrapped = body + paint(" "+strings.Repeat("─", max(0, limit-ansi.StringWidth(body)-1)), sgrFaint)
		case r.words:
			wrapped = ansi.Wrap(body, min(limit, proseWidth), "")
		}
		if below != "" {
			wrapped += "\n" + below
		}
		parts := balance(strings.Split(wrapped, "\n"))
		if r.selected && first < 0 {
			first = len(lines)
		}
		for i, part := range parts {
			lead := r.prefix
			if i > 0 {
				lead = strings.Repeat(" ", max(indent, r.continuation))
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
		crumbs = append(crumbs, m.boardName(d.owner), safe(d.data.task.Title))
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
// the project, and empty otherwise.
func (m *Model) boardName(owner project.ID) string {
	if board := m.saved.board; m.hasData && board.ProjectID == owner {
		return safe(board.Name)
	}
	return ""
}

// boardTitle is a task's title from the board snapshot when it belongs to
// the project and holds the card, and empty otherwise. No read is made.
func (m *Model) boardTitle(owner project.ID, task tracking.TaskID) string {
	if m.boardName(owner) == "" {
		return ""
	}
	cards := make([]tracking.OverviewCard, 0, len(m.saved.all)+len(m.saved.board.Cards))
	for _, card := range m.saved.all {
		cards = append(cards, card.OverviewCard)
	}
	for _, card := range append(cards, m.saved.board.Cards...) {
		if card.TaskID == task {
			return safe(card.Title)
		}
	}
	return ""
}

func (d *detailState) tabs() string {
	if d.panel > talks {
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
	workflow := keyHint{"a", "workflow actions"}
	var rest []keyHint
	switch d.panel {
	case inbox:
		rest = []keyHint{{"?", "keys"}, {"⏎", "read"}, {"esc", "board"}, {"q", "quit"}}
	case inboxEntry:
		rest = []keyHint{{"?", "keys"}, {"⏎", "preview"}, {"t", "task"}, workflow, {"esc", "back"}}
	case versions:
		rest = []keyHint{{"?", "keys"}, {"↑↓", "select"}, {"⏎", "preview"}, {"esc", "back"}}
	case preview:
		rest = []keyHint{{"?", "keys"}, {"↑↓", "scroll"}, workflow, {"esc", "back"}}
	case artifacts:
		rest = []keyHint{{"?", "keys"}, {"Tab", "tabs"}, {"⏎", "preview"}, {"v", "versions"}, workflow, {"esc", "back"}}
	case talks:
		rest = []keyHint{{"?", "keys"}, {"Tab", "tabs"}, {"esc", "back"}}
	case summary:
		rest = []keyHint{{"?", "keys"}, {"Tab", "tabs"}, {"↑↓", "section"}, {"space", "fold"}, workflow, {"esc", "back"}}
	default:
		rest = []keyHint{{"?", "keys"}, {"Tab", "tabs"}, workflow, {"esc", "back"}}
	}
	return detailHints(rest...)
}

type detailLayout struct {
	width  int
	height int
	side   []string
	// pinned is the Summary's identity rows, kept above the scrolling body
	// on narrow terminals.
	pinned []string
	footer []string
}

func (m *Model) detailLayout(d *detailState, header int) detailLayout {
	frame := detailLayout{width: m.width, footer: []string{d.hints()}}
	frame.height = max(1, m.height-header-1)
	switch {
	case m.move != nil:
		frame.footer = []string{m.moveKeys()}
	case m.menu != nil:
		frame.footer = []string{m.menuKeys()}
	}
	if !d.taskLoaded() || d.confirmation != nil || m.menu != nil || m.move != nil {
		return frame
	}

	phase := d.data.task.Phase
	h := m.harnessFor(d.flow, phase)
	dir, blocked := m.dispatchTarget(d.owner, h)
	offer := offer{harness: h, dir: dir, blocked: blocked}
	frame.footer = m.detailFooter(d, offer)
	frame.height = max(1, m.height-header-len(frame.footer))
	if m.width >= sidebarThreshold {
		frame.width -= sidebarWidth
		frame.side = m.sidebar(d, offer, sidebarWidth-2, frame.height)
		return frame
	}
	// Below the threshold the sidebar is one line until A expands it, and
	// the identity rows stay above the body when they all fit.
	frame.side = []string{m.collapsedSidebar(d, offer, m.width)}
	if d.sidebar {
		frame.side = m.sidebar(d, offer, m.width, max(1, min(12, frame.height/2)))
	}
	frame.height -= min(len(frame.side), frame.height-1)
	if d.panel == summary {
		if pinned, _, _ := layoutRows(d.identityRows(m), frame.width); len(pinned) < frame.height {
			frame.pinned = pinned
			frame.height -= len(pinned)
		}
	}
	return frame
}

func (m *Model) detailView() []string {
	d := m.detail()
	lines := m.detailHeader(d)
	frame := m.detailLayout(d, len(lines))
	body, start, space := m.detailBody(d, frame)
	body = body[start:min(len(body), start+space)]
	for len(body) < space {
		body = append(body, "")
	}
	if frame.side != nil && m.width < sidebarThreshold {
		room := max(0, m.height-len(lines)-len(frame.footer)-len(frame.pinned)-space)
		lines = append(lines, frame.side[:min(len(frame.side), room)]...)
		lines = append(lines, frame.pinned...)
	}
	for i, row := range body {
		if frame.side != nil && m.width >= sidebarThreshold {
			side := ""
			if i < len(frame.side) {
				side = frame.side[i]
			}
			row = ansi.Truncate(row, frame.width, "")
			row += strings.Repeat(" ", frame.width-ansi.StringWidth(row)) + m.tint("│", toneRule) + " " + side
		}
		lines = append(lines, row)
	}
	lines = append(lines, frame.footer...)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, "")
	}
	return lines
}

func (m *Model) detailHeader(d *detailState) []string {
	lines := []string{m.breadcrumb(d), d.tabs()}
	if d.output != "" {
		// The reason a session did not open can be longer than a line. It
		// gives way to a box to confirm, and always to the body and the footer.
		rows := max(1, (m.height-6)/2)
		if d.confirmation != nil || m.menu != nil || m.move != nil {
			rows = 1
		}
		lines = append(lines, strings.Split(ansi.Wrap(d.output, m.width, ""), "\n")...)
		if len(lines) > 2+rows {
			lines = lines[:2+rows]
			lines[1+rows] = ansi.Truncate(lines[1+rows], m.width-1, "") + "…"
		}
	}
	if m.result != "" {
		lines = append(lines, m.result)
	}
	return lines
}

// detailFrame lays out the main column and returns its first visible line
// and available rows for scrolling. The sidebar is independently pinned.
func (m *Model) detailFrame(d *detailState) ([]string, int, int) {
	return m.detailBody(d, m.detailLayout(d, len(m.detailHeader(d))))
}

func (m *Model) detailBody(d *detailState, frame detailLayout) (body []string, start, space int) {
	space = frame.height
	start, first, last, follow := d.scroll, -1, -1, !d.free
	switch {
	case m.move != nil:
		body, start = m.moveLines(space), 0
	case d.busy || d.loading:
		body = []string{"Loading current evidence…"}
	case d.data.err != nil:
		body = []string{evidenceError(d.data.err)}
	case m.menu != nil:
		body, start = m.menuLines(), 0
	case d.confirmation != nil:
		body, first, last = d.confirmation.lines(m.width)
		start, follow = d.confirmation.scroll, true
	default:
		rows := d.contents(m)
		switch {
		case d.panel == talks:
			rows = m.talkRows(d)
		case frame.pinned != nil:
			rows = d.summaryRows(m)
		}
		if d.data.next != "" {
			rows = append(rows, textRow(paint("More records on PgDn", sgrFaint)))
		}
		if d.panel == summary {
			running := 0
			for _, run := range d.data.runs.History {
				if d.data.runs.CandidateDetails[run].State == tracking.DaemonRunRunning {
					running++
				}
			}
			if running > 0 {
				rows = append([]detailRow{textRow(m.tint(countLabel(running, "daemon run")+" running", toneDim))}, rows...)
			}
		}
		if frame.side != nil {
			for i := range rows {
				if rows[i].prefix == "" && rows[i].body != "" && !rows[i].ruled {
					rows[i].continuation = 2
				}
			}
		}
		body, first, last = layoutRows(rows, frame.width)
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

// author names who recorded something: the author, else the source.
func author(p tracking.Provenance) string {
	switch {
	case p.Author != "":
		return safe(p.Author)
	case p.Source != "":
		return string(p.Source)
	}
	return "unknown source"
}

// artifactName is an artifact version's title and version, with its short
// ID as the tail. Without a title the short ID is the name.
func artifactName(item tracking.ArtifactVersion) (name, tail string) {
	version := fmt.Sprintf(" /%d", item.Version)
	if item.Title == "" {
		return shortText(string(item.ID)) + version, ""
	}
	return safe(item.Title) + version, shortText(string(item.ID))
}

// shortDigest is the first eight and last five characters of a digest.
func shortDigest(digest string) string {
	if len(digest) <= 13 {
		return digest
	}
	return digest[:8] + "…" + digest[len(digest)-5:]
}

func (d *detailState) contents(m *Model) []detailRow {
	switch d.panel {
	case inbox:
		return d.inboxRows()
	case inboxEntry:
		return d.entryRows(m)
	case summary:
		return d.taskRows(m)
	case preview:
		item := d.data.artifact
		integrity := fmt.Sprintf("Verified preview · %d bytes · SHA-256 %s", item.Size, shortDigest(item.SHA256))
		if item.Size > previewLimit {
			integrity = fmt.Sprintf("Metadata only · %d bytes · recorded SHA-256 %s", item.Size, shortDigest(item.SHA256))
		}
		name, tail := artifactName(item)
		body := []detailRow{proseRow(evidenceText(d.data.body))}
		if markdownPreview(item.Title, d.data.body) {
			body = markdownRows(d.data.body)
		}
		return append([]detailRow{namedRow("Artifact", name, tail),
			fieldRow("Provenance", provenanceText(item.Provenance)+" · "+stamp(item.RecordedAt)), fieldRow("Integrity", integrity),
			textRow("")}, body...)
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

// entryRows name the entry's project from the board and its task from the
// board's card when the board holds them; otherwise the short IDs stand.
func (d *detailState) entryRows(m *Model) []detailRow {
	entry := d.data.entry
	read, resolution := "unread", "open"
	if entry.Read != nil {
		read = fmt.Sprintf("by %s · %s", safe(entry.Read.Actor), d.when(entry.Read.At))
	}
	if r := entry.Resolution; r != nil {
		resolution = fmt.Sprintf("%s by %s · %s", safe(string(r.Disposition)), safe(r.Actor), d.when(r.At))
	}
	rows := []detailRow{fieldRow("Entry", fmt.Sprintf("%s · revision %d", entry.ID, entry.Revision)), fieldRow("Kind", safe(string(entry.Kind))),
		namedRow("Project", m.boardName(entry.ProjectID), shortText(string(entry.ProjectID))),
		namedRow("Task", m.boardTitle(entry.ProjectID, entry.TaskID), shortID(entry.TaskID)),
		fieldRow("Created", d.when(entry.CreatedAt)), fieldRow("Source", provenanceText(entry.Provenance))}
	if len(entry.Artifacts) != 0 {
		rows = append(rows, headingRow("Evidence"))
	}
	for i, item := range entry.Artifacts {
		rows = append(rows, recordRow(i == d.index, fmt.Sprintf("%s/%d", shortText(string(item.ID)), item.Version)))
	}
	rows = append(append(rows, headingRow("Message")), markdownRows(entry.Message)...)
	if entry.ActionHint != "" {
		rows = append(append(rows, headingRow("Recorded hint")), markdownRows(entry.ActionHint)...)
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

// taskRows is the Summary: identity and state rows that always show, then
// the collapsible sections: the reports, relationships and release.
func (d *detailState) taskRows(m *Model) []detailRow {
	return append(d.identityRows(m), d.summaryRows(m)...)
}

// identityRows say which task this is: its title with the short ID and
// revision dim, then phase, status, pull request and project.
func (d *detailState) identityRows(m *Model) []detailRow {
	t := d.data.task
	style := declaredPhase(d.flow, t.Phase).StatusStyles[string(t.Status)]
	rows := []detailRow{namedRow("Task", safe(t.Title), fmt.Sprintf("%s · rev %d", shortID(t.ID), t.Revision)),
		fieldRow("Phase", phaseName(t.Phase)), fieldRow("Status", m.statusName(t.Status, style))}
	if t.PRURL != "" {
		rows = append(rows, fieldRow("Pull request", t.PRURL))
	}
	projectID := shortText(string(t.ProjectID))
	if boardName := m.boardName(d.owner); boardName != "" {
		projectID = boardName + " · " + projectID
	}
	return append(rows, fieldRow("Project", projectID))
}

// summaryRows are the Summary rows after the identity: dispatch tokens and
// marks, then the collapsible sections.
func (d *detailState) summaryRows(m *Model) []detailRow {
	t := d.data.task
	var rows []detailRow
	for _, session := range m.taskSessions(d.owner, d.task) {
		if session.Labels.DispatchToken != "" {
			rows = append(rows, fieldRow("Dispatch", safe(session.ID)+" · "+safe(session.Labels.DispatchToken)))
		}
	}
	if t.ExternalReview {
		rows = append(rows, textRow("Historical external PR review"))
	}
	if t.Stopped {
		rows = append(rows, textRow(paint("Task stopped", sgrRed)))
	}
	// Every section starts after a blank line with a ruled header. The
	// selected section's header and rows anchor scrolling, so moving to a
	// section shows as much of it as fits, header first.
	for i, s := range d.sections() {
		selected := i == d.index
		rows = append(rows, textRow(""), d.sectionRow(s, selected))
		if d.folded(s) {
			continue
		}
		for _, r := range s.rows {
			r.selected = selected
			rows = append(rows, r)
		}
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
func (m *Model) statusName(status tracking.Status, style flow.StatusStyle) string {
	if !flow.ValidStatus(string(status)) && style == (flow.StatusStyle{}) {
		return safe(string(status))
	}
	label := labelForStatus(status).styled(style)
	if label.tone != nil {
		label.glyph = m.tint(label.glyph, *label.tone)
	}
	return label.glyph + " " + label.name
}

// emptyRecords says what an empty record tab holds.
var emptyRecords = map[panel]string{
	comments:  "No comments yet",
	artifacts: "No artifacts yet · skills attach plans and reports here",
	decisions: "No decisions yet · a harness records one when it asks you something",
	versions:  "No versions yet",
}

// historyRows list a record tab's page. The page header appears only when
// there is more than one page: with the total once the last page is read.
func (d *detailState) historyRows() []detailRow {
	var rows []detailRow
	page := len(d.pages) + 1
	switch {
	case d.data.next != "":
		rows = append(rows, textRow(paint(fmt.Sprintf("Page %d · more", page), sgrFaint)))
	case page > 1:
		rows = append(rows, textRow(paint(fmt.Sprintf("Page %d of %d", page, page), sgrFaint)))
	}
	for i, item := range d.data.artifacts {
		name, tail := artifactName(item)
		r := recordRow(i == d.index, fmt.Sprintf("%s · %d bytes", name, item.Size))
		r.tail = tail
		rows = append(rows, r, nestedRow(d.recorded(item.Provenance, item.RecordedAt)))
	}
	for _, item := range d.data.comments {
		rows = append(rows, namedRow("Comment", author(item.Provenance)+" · "+agentAge(d.now(), item.RecordedAt), shortText(string(item.ID))),
			d.recorded(item.Provenance, item.RecordedAt))
		rows = append(rows, markdownRows(item.Body)...)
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
	if len(d.data.artifacts)+len(d.data.comments)+len(d.data.decisions) == 0 {
		empty := "No records on this page"
		if page == 1 {
			empty = emptyRecords[d.panel]
		}
		rows = append(rows, textRow(empty))
	}
	return rows
}

// confirmationWidth bounds the decision box on wide terminals.
const confirmationWidth = 66

// wrapWords wraps text at its spaces within limit columns. Only a token
// wider than the limit is broken; a hyphen is not a break, so IDs, paths
// and timestamps stay whole.
func wrapWords(s string, limit int) string {
	var lines []string
	line := ""
	for _, word := range strings.Split(s, " ") {
		switch {
		case ansi.StringWidth(word) > limit:
			if line != "" {
				lines = append(lines, line)
			}
			parts := strings.Split(ansi.Hardwrap(word, limit, true), "\n")
			lines, line = append(lines, parts[:len(parts)-1]...), parts[len(parts)-1]
		case line == "":
			line = word
		case ansi.StringWidth(line)+1+ansi.StringWidth(word) <= limit:
			line += " " + word
		default:
			lines, line = append(lines, line), word
		}
	}
	return strings.Join(append(lines, line), "\n")
}

// lines renders the action chooser or, once chosen, a box with the exact
// subject the daemon re-checks. The subject is wrapped, never truncated.
func (c *confirmation) lines(width int) ([]string, int, int) {
	if !c.chosen {
		heading := "Workflow actions"
		if c.skillPicker {
			heading = "Choose a phase skill"
		}
		if first := c.items; len(first) > 0 && (first[0].attach.ID != "" || first[0].end.ID != "") {
			heading = "Running sessions"
		}
		rows := []detailRow{headingRow(heading)}
		if c.output != "" {
			rows = append(rows, textRow(c.output))
		}
		for index, item := range c.items {
			label := item.label
			if c.digits() && index < sessionNumbers {
				label = fmt.Sprintf("[%d] %s", index+1, label)
			}
			rows = append(rows, recordRow(index == c.index, label))
		}
		return layoutRows(rows, width)
	}
	item := c.items[c.index]
	outer := max(12, min(confirmationWidth, width))
	inner := outer - 4
	title := ansi.Truncate(item.label, outer-6, "…")
	styles := []sgr{sgrBold}
	if item.end.ID != "" {
		styles = append(styles, sgrRed)
	}
	lines := []string{"┌─ " + paint(title, styles...) + " " + strings.Repeat("─", outer-5-ansi.StringWidth(title)) + "┐"}
	add := func(content string) {
		lines = append(lines, "│ "+content+strings.Repeat(" ", max(0, inner-ansi.StringWidth(content)))+" │")
	}
	// Labelled values wrap at spaces; only a token longer than the row is
	// broken. An empty label continues the row above.
	labelled := func(label, value string) {
		for i, part := range balance(strings.Split(wrapWords(value, max(1, inner-9)), "\n")) {
			if i == 0 && label != "" {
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
	words := wrapWords
	exact := func(s string, limit int) string { return ansi.Hardwrap(s, limit, true) }
	// The box opens with the name; the exact subject the daemon re-checks
	// follows, dim, when there is a name.
	if item.name != "" {
		labelled("Subject", item.name)
		labelled("", paint(item.subject, sgrFaint))
	} else {
		labelled("Subject", item.subject)
	}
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
	launch, resume := item.dispatch.TaskID != "", item.reopen.TaskID != ""
	if item.profile != "" {
		plain(item.profile, words, sgrFaint)
	}
	if launch {
		if item.dispatch.Inline {
			plain(inlineNote(item.dispatch.Harness), words, sgrFaint)
		}
		where := " here"
		if item.dispatch.Dir != "" {
			where = " in " + pathTail(safe(item.dispatch.Dir), inner)
		}
		if item.note != "" {
			plain(item.note, words, sgrFaint)
		}
		if c.background {
			plain("Opens "+item.dispatch.Harness.Name()+where+" in a background session. "+sessionhost.ReturnKeys+" returns here and leaves it running.", words, sgrFaint)
			plain("The daemon records the session and starts no daemon run.", words, sgrFaint)
		} else {
			plain("Opens "+item.dispatch.Harness.Name()+where+" and returns on exit.", words, sgrFaint)
			plain("Shipit records nothing and starts no background run.", words, sgrFaint)
		}
	} else if item.lost {
		plain("tmux does not list this session, and the daemon cannot prove that it ended. Ending it frees the card and the run's checkout. "+
			"The daemon refuses while a process works in that checkout.", words, sgrFaint)
	} else if item.end.ID != "" {
		plain("Ends the session and its harness. Work the harness has not saved is lost.", words, sgrFaint)
	} else if resume {
		if item.note != "" {
			plain(item.note, words, sgrFaint)
		}
		for _, line := range reopenLines(c, item.reopen, inner) {
			plain(line, words, sgrFaint)
		}
	} else {
		labelled("Check", "the daemon re-checks this subject before it applies")
	}
	add("")
	switch {
	case collecting && launch:
		add(paint("⏎", sgrBold) + " continue   " + paint("⇧⏎", sgrBold) + " new line   " + paint("esc", sgrBold) + " cancel")
	case collecting:
		add(paint("⏎", sgrBold) + " continue   " + paint("esc", sgrBold) + " cancel")
	case launch:
		add(paint("⏎", sgrBold) + " launch   " + paint("h", sgrBold) + " harness   " + paint("esc", sgrBold) + " cancel")
	case resume:
		add(paint("⏎", sgrBold) + " resume   " + paint("esc", sgrBold) + " cancel")
	default:
		add(paint("y", sgrBold) + " confirm   " + paint("esc", sgrBold) + " cancel")
	}
	return append(lines, "└"+strings.Repeat("─", outer-2)+"┘"), -1, -1
}
