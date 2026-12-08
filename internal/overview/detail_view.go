package overview

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func (m *Model) detailView() []string {
	d := m.detail()
	var heading, keys string
	switch d.panel {
	case inbox:
		heading, keys = "Inbox", "↑↓ Select · Enter Read · PgUp/PgDn · Esc Board · r Refresh · q Quit"
	case inboxEntry:
		heading, keys = "Inbox entry", "↑↓ Evidence · Enter Preview · t Task · a Actions · Esc Back · q Quit"
	case versions:
		heading, keys = "Artifact versions", "↑↓ Select · Enter Preview · PgUp/PgDn · Esc Back · q Quit"
	case preview:
		heading, keys = "Artifact preview", "↑↓ / PgUp/PgDn Scroll · a Actions · Esc Back · q Quit"
	default:
		heading, keys = detailTabs[d.panel], "Tab View · ↑↓ / PgUp/PgDn · Enter Preview · v Versions · a Actions · Esc Back"
	}
	lines := []string{"Shipit  /  " + heading, keys}
	if d.output != "" {
		lines = append(lines, d.output)
	}
	if d.busy || d.loading {
		return append(lines, "Loading current evidence…")
	}
	if d.data.err != nil {
		return append(lines, evidenceError(d.data.err))
	}
	var body []string
	if d.confirmation != nil {
		confirmation := d.confirmation
		body = confirmation.lines(m.height - len(lines))
		if confirmation.chosen {
			last := len(body) - 1
			lines = append(lines, body[last])
			body = body[:last]
		}
	} else {
		body = d.contents()
		if d.data.next != "" {
			body = append(body, "More records on PgDn")
		}
	}
	wrapped := strings.Split(ansi.Hardwrap(strings.Join(body, "\n"), m.width, true), "\n")
	start := clamp(d.scroll, 0, max(0, len(wrapped)-1))
	if d.confirmation != nil {
		start = clamp(d.confirmation.scroll, 0, max(0, len(wrapped)-1))
	} else if d.itemCount() != 0 && d.index >= 0 {
		// Keep the selected record on screen, while still allowing page-local scrolling.
		for i, line := range wrapped {
			if strings.HasPrefix(line, "> ") {
				start = max(start, i-max(0, m.height-len(lines)-1))
				break
			}
		}
	}
	return append(lines, wrapped[start:]...)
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

func stamp(at time.Time) string {
	if at.IsZero() {
		return "unknown"
	}
	return at.UTC().Format(time.RFC3339Nano)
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
		case unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c':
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

func provenance(p tracking.Provenance, at time.Time) string {
	return fmt.Sprintf("Source %s · author %s · reference %s · %s", p.Source, safe(p.Author), safe(p.Reference), stamp(at))
}

func (d *detailState) contents() []string {
	switch d.panel {
	case inbox:
		return d.inboxRows()
	case inboxEntry:
		return d.entryRows()
	case summary:
		return d.taskRows()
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
		return []string{fmt.Sprintf("%s · %s/%d", safe(item.Title), item.ID, item.Version), provenance(item.Provenance, item.RecordedAt),
			integrity, evidenceText(d.data.body)}
	default:
		return d.historyRows()
	}
}

func (d *detailState) inboxRows() []string {
	if len(d.data.inbox) == 0 {
		return []string{"No inbox entries on this page"}
	}
	var lines []string
	for i, entry := range d.data.inbox {
		lines = append(lines, fmt.Sprintf("%s%s · %s · %s", marker(i == d.index), entry.Kind, inboxState(entry), safe(entry.Message)))
	}
	return lines
}

func inboxState(entry tracking.InboxEntry) string {
	read, resolution := "unread", "unresolved"
	if entry.Read != nil {
		read = "read"
	}
	if entry.Resolution != nil {
		resolution = string(entry.Resolution.Disposition)
	}
	return read + " / " + resolution
}

func (d *detailState) entryRows() []string {
	entry := d.data.entry
	lines := []string{fmt.Sprintf("%s · revision %d · %s", entry.ID, entry.Revision, inboxState(entry)),
		fmt.Sprintf("Project %s", entry.ProjectID),
		fmt.Sprintf("Task %s · %s", entry.TaskID, entry.Kind), provenance(entry.Provenance, entry.CreatedAt)}
	for i, item := range entry.Artifacts {
		lines = append(lines, fmt.Sprintf("%sEvidence %s/%d", marker(i == d.index), item.ID, item.Version))
	}
	lines = append(lines, evidenceText(entry.Message))
	if entry.ActionHint != "" {
		lines = append(lines, "Recorded hint", evidenceText(entry.ActionHint))
	}
	if entry.Read != nil {
		lines = append(lines, fmt.Sprintf("Read by %s · %s", safe(entry.Read.Actor), stamp(entry.Read.At)))
	}
	if entry.Resolution != nil {
		lines = append(lines, fmt.Sprintf("Resolved by %s · %s", safe(entry.Resolution.Actor), stamp(entry.Resolution.At)),
			evidenceText(entry.Resolution.Note))
	}
	return lines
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

func (d *detailState) taskRows() []string {
	t := d.data.task
	lines := []string{safe(t.Title), fmt.Sprintf("Task %s · revision %d · %s / %s", t.ID, t.Revision, t.Phase, t.Status),
		fmt.Sprintf("Project %s", t.ProjectID)}
	if t.ExternalReview {
		lines = append(lines, "External PR review · QA decisions with PR source or recovery use shipit task retry-qa")
	}
	if t.Stopped {
		lines = append(lines, "Task stopped")
	}
	if d.graphReady() {
		graph := d.data.graph
		lines = append(lines, "Graph "+graph.GraphRevision, fmt.Sprintf("Parent %s · children %v", graph.ParentID, graph.ChildIDs),
			fmt.Sprintf("Dependencies %v · dependents %v", graph.DependencyIDs, graph.DependentIDs))
	} else {
		lines = append(lines, "Relationship evidence unavailable")
	}
	if t.Split.ParentID != "" {
		lines = append(lines, fmt.Sprintf("Split parent %s · shared plan %s/%d", t.Split.ParentID, t.Split.SharedPlan.ArtifactID, t.Split.SharedPlan.Version))
	}
	pr, _ := prSubject(t.PR)
	lines = append(lines, fmt.Sprintf("%s · head generation %d", pr, t.PRHeadRevision),
		fmt.Sprintf("Released plan %s/%d · decision %d · Build decision %d", t.Plan.ArtifactID, t.Plan.Version, t.DecisionVersion, t.BuildDecisionVersion))
	delivery := t.Delivery
	switch {
	case delivery.State == "":
		lines = append(lines, "No recorded delivery evidence")
	case delivery.Aggregate:
		lines = append(lines, fmt.Sprintf("Aggregate delivery · %s · observed %s", delivery.State, stamp(delivery.ObservedAt)))
	default:
		lines = append(lines, fmt.Sprintf("Delivery %s · deployment %s · revision %s · attempt %s", delivery.State,
			safe(delivery.DeploymentID), delivery.Revision, delivery.Attempt),
			fmt.Sprintf("Actual %s · observed %s · time source %s", stamp(delivery.ActualAt), stamp(delivery.ObservedAt), safe(delivery.TimeSource)))
	}
	if delivery.Reason != "" || delivery.Evidence != "" {
		lines = append(lines, evidenceText(delivery.Reason), evidenceText(delivery.Evidence))
	}
	lines = append(lines, "Original report", evidenceText(t.OriginalReport))
	if t.Description != t.OriginalReport {
		lines = append(lines, "Current description", evidenceText(t.Description))
	}
	return lines
}

func (d *detailState) historyRows() []string {
	lines := []string{fmt.Sprintf("Task %s · page %d", d.task, len(d.pages)+1)}
	for i, item := range d.data.artifacts {
		lines = append(lines, fmt.Sprintf("%s%s · %s/%d · %d bytes", marker(i == d.index), safe(item.Title), item.ID, item.Version, item.Size),
			provenance(item.Provenance, item.RecordedAt))
	}
	for _, item := range d.data.comments {
		lines = append(lines, fmt.Sprintf("Comment %s · %s", item.ID, provenance(item.Provenance, item.RecordedAt)), evidenceText(item.Body))
	}
	for _, item := range d.data.decisions {
		pr, _ := prSubject(item.PR)
		lines = append(lines, fmt.Sprintf("Decision %d · %s · %s · %s", item.Version, item.Action, safe(item.Actor), stamp(item.RecordedAt)),
			fmt.Sprintf("Task revision %d · plan %s/%d · %s", item.ReviewedRevision, item.Plan.ArtifactID, item.Plan.Version, pr))
		if item.Handoff != nil {
			lines = append(lines, fmt.Sprintf("Reviewed source %s · graph %s", item.Handoff.SourceCommit, item.Handoff.GraphRevision))
		}
		if item.PRSource != "" {
			lines = append(lines, "PR source "+item.PRSource)
		}
	}
	if len(lines) == 1 {
		lines = append(lines, "No records on this page")
	}
	return lines
}

func (d *detailState) monitoringRows() []string {
	view := d.data.monitoring
	lines := []string{fmt.Sprintf("Task %s · revision %d · monitoring plan %d", view.TaskID, view.TaskRevision, view.PlanVersion)}
	if view.BlockedReason != "" {
		lines = append(lines, evidenceText(view.BlockedReason))
	}
	if view.Source.QAReport.ID != "" {
		lines = append(lines, fmt.Sprintf("QA source %s · run %s · report %s/%d · e Preview", view.Source.PRSource, view.Source.QARun, view.Source.QAReport.ID, view.Source.QAReport.Version))
	}
	if view.ExecutionGap != "" {
		lines = append(lines, evidenceText(view.ExecutionGap))
	}
	if s := view.Schedule; s != nil {
		lines = append(lines, fmt.Sprintf("Schedule %s · plan %d · deployment %s", s.ID, s.PlanVersion, safe(s.DeploymentID)),
			fmt.Sprintf("Anchor %s · %s", stamp(s.Anchor), s.AnchorSource))
		if source := s.Source; source.ReleaseDecision != 0 {
			lines = append(lines, fmt.Sprintf("Release source %s/%d · decision %d", source.ReleasePlan.ArtifactID, source.ReleasePlan.Version, source.ReleaseDecision))
		} else if source.PRSource != "" {
			lines = append(lines, fmt.Sprintf("PR source %s · QA run %s · report %s/%d", source.PRSource, source.QARun, source.QAReport.ID, source.QAReport.Version))
		}
		for i, job := range s.Jobs {
			lines = append(lines, fmt.Sprintf("%sWindow %d · %s · revision %d · due %s", marker(i == d.index), i+1, job.State, job.Revision, stamp(job.Due)),
				fmt.Sprintf("  Intent %s · decision %d · inbox %s", stamp(job.Intent), job.Decision, job.Notice))
		}
		for _, gap := range s.Gaps {
			lines = append(lines, "Setup gap · "+evidenceText(gap))
		}
		for _, a := range view.Attempts {
			lines = append(lines, fmt.Sprintf("Window %d · run %s · outcome %s · observed %s", a.Window, a.RunID, a.Outcome, stamp(a.ObservedAt)),
				evidenceText(a.Reason))
			if a.Evidence != nil {
				lines = append(lines, fmt.Sprintf("Native evidence %s/%d", a.Evidence.ID, a.Evidence.Version))
			}
		}
	}
	return lines
}

func (d *detailState) nativeRows() []string {
	status := d.data.native
	lines := []string{fmt.Sprintf("Task %s · revision %d", status.TaskID, d.data.task.Revision)}
	if last := status.Last; last != nil {
		lines = append(lines, fmt.Sprintf("Last attempt %s · %s · %s", last.AttemptID, last.Adapter, last.State))
		if last.Held() {
			lines = append(lines, "Native ownership is held. Inspect shipit session status.")
		}
	}
	for i, candidate := range status.Candidates {
		lines = append(lines, marker(i == d.index)+"Run "+string(candidate))
	}
	if len(status.Candidates) == 0 {
		lines = append(lines, "No verified continuation with a ready workspace")
	}
	if status.MoreCandidates {
		lines = append(lines, "More runs are available through shipit session open --run-id.")
	}
	return lines
}

func (c *confirmation) lines(height int) []string {
	if !c.chosen {
		lines := []string{"Choose action · ↑↓ Select · Enter Review · Esc Cancel"}
		if c.output != "" {
			lines = append(lines, c.output)
		}
		start := max(0, c.index-max(0, height-len(lines)-1))
		for index, item := range c.items[start:] {
			lines = append(lines, marker(index+start == c.index)+item.label)
		}
		return lines
	}
	item := c.items[c.index]
	lines := []string{item.label, item.subject}
	if len(c.values) < len(c.inputs) {
		index := len(c.values)
		lines = append(lines, c.inputs[index], "> "+c.text+"_", "Enter Continue · Esc Cancel")
		if c.output != "" {
			lines = append(lines[:len(lines)-1], c.output, lines[len(lines)-1])
		}
		return lines
	}
	for i, value := range c.values {
		lines = append(lines, c.inputs[i]+" · "+value)
	}
	return append(lines, "y Confirm · Esc Cancel")
}
