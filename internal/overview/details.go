package overview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

type interactions interface {
	GetTask(context.Context, project.ID, tracking.TaskID) (tracking.Task, error)
	GetTaskRelationships(context.Context, project.ID, tracking.TaskID) (daemon.RelationshipSnapshot, error)
	ListComments(context.Context, project.ID, tracking.TaskID, tracking.PageRequest) (tracking.Page[tracking.Comment], error)
	ListArtifacts(context.Context, project.ID, tracking.TaskID, tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error)
	GetArtifactVersion(context.Context, project.ID, tracking.TaskID, tracking.ArtifactID, uint64) (tracking.ArtifactVersion, error)
	ListArtifactVersions(context.Context, project.ID, tracking.TaskID, tracking.ArtifactID, tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error)
	ExportArtifact(context.Context, project.ID, tracking.TaskID, tracking.ArtifactID, uint64, io.Writer) (tracking.ArtifactVersion, error)
	ListTaskDecisions(context.Context, project.ID, tracking.TaskID, tracking.PageRequest) (tracking.Page[tracking.HumanDecision], error)
	InspectTAD(context.Context, project.ID, tracking.TaskID, string) (tracking.TADView, error)
	NativeStatus(context.Context, project.ID, tracking.TaskID) (tracking.NativeStatus, error)
	ListInboxEntries(context.Context, project.ID, tracking.InboxFilter, tracking.PageRequest) (tracking.Page[tracking.InboxEntry], error)
	GetInboxEntry(context.Context, project.ID, tracking.InboxID) (tracking.InboxEntry, error)
	AcknowledgeInboxEntry(context.Context, project.ID, tracking.InboxID, uint64, string) (tracking.InboxEntry, error)
	ResolveInboxEntry(context.Context, project.ID, tracking.InboxID, uint64, tracking.InboxResolutionInput) (tracking.InboxEntry, error)
}

type panel int

const (
	summary panel = iota
	comments
	artifacts
	decisions
	monitoring
	native
	talks
	versions
	preview
	inbox
	inboxEntry
	projectSessions
	projectTalks
)

var detailTabs = []string{"Summary", "Comments", "Artifacts", "Decisions", "Monitoring", "Native", "Conversations"}

type detailLocation struct {
	owner    project.ID
	task     tracking.TaskID
	panel    panel
	cursor   string
	artifact tracking.ArtifactVersion
	entry    tracking.InboxID
}

type detailPage struct {
	task       tracking.Task
	graph      daemon.RelationshipSnapshot
	graphErr   error
	comments   []tracking.Comment
	artifacts  []tracking.ArtifactVersion
	decisions  []tracking.HumanDecision
	monitoring tracking.TADView
	native     tracking.NativeStatus
	nativeErr  error
	inbox      []tracking.InboxEntry
	entry      tracking.InboxEntry
	body       string
	artifact   tracking.ArtifactVersion
	next       string
	err        error
}

type detailLoaded struct {
	generation uint64
	detailPage
}

type detailState struct {
	detailLocation
	data         detailPage
	pages        []string
	index        int
	scroll       int
	free         bool // the operator scrolled since the selection last moved
	loading      bool
	confirmation *confirmation
	flow         tracking.FlowView
	busy         bool
	output       string
	// pending is a board dispatch key that applies once the task loads.
	pending string
	// returnTo is the session the person just left running; Enter returns
	// to it until the next key.
	returnTo string
	// folds is the session's Summary section state, shared by every view.
	folds map[foldKey]bool
	// now is the display clock for relative ages; tests inject a fake.
	now func() time.Time
	// talks is the task's latest conversation list, nil until read.
	talks    *conversationsListed
	liveRuns []sessionhost.Session
	skills   skillPreview
}

const previewLimit = 32 * 1024

func readDetail(ctx context.Context, client interactions, at detailLocation) (data detailPage) {
	page := tracking.PageRequest{Cursor: at.cursor, Limit: 8}
	switch at.panel {
	case inbox:
		result, err := client.ListInboxEntries(ctx, at.owner, tracking.InboxFilter{}, page)
		data.inbox, data.next, data.err = result.Items, result.NextCursor, err
	case inboxEntry:
		data.entry, data.err = client.GetInboxEntry(ctx, at.owner, at.entry)
	case projectSessions, projectTalks:
		// The session host and harness stores supply all project session rows.
	default:
		data.task, data.err = client.GetTask(ctx, at.owner, at.task)
		if data.err == nil {
			data.readTaskSection(ctx, client, at, page)
			data.native, data.nativeErr = client.NativeStatus(ctx, at.owner, at.task)
			if data.nativeErr != nil {
				data.native = tracking.NativeStatus{}
			}
			if at.panel == native || at.panel == talks {
				data.err = data.nativeErr
			}
		}
	}
	return data
}

func (data *detailPage) readTaskSection(ctx context.Context, client interactions, at detailLocation, page tracking.PageRequest) {
	switch at.panel {
	case summary:
		data.graph, data.graphErr = client.GetTaskRelationships(ctx, at.owner, at.task)
	case comments:
		result, err := client.ListComments(ctx, at.owner, at.task, page)
		data.comments, data.next, data.err = result.Items, result.NextCursor, err
	case artifacts:
		result, err := client.ListArtifacts(ctx, at.owner, at.task, page)
		data.artifacts, data.next, data.err = result.Items, result.NextCursor, err
	case decisions:
		result, err := client.ListTaskDecisions(ctx, at.owner, at.task, page)
		data.decisions, data.next, data.err = result.Items, result.NextCursor, err
	case monitoring:
		data.monitoring, data.err = client.InspectTAD(ctx, at.owner, at.task, "")
		if data.err == nil && data.task.Revision != data.monitoring.TaskRevision {
			data.err = tracking.ErrConflict
		}
	case versions:
		result, err := client.ListArtifactVersions(ctx, at.owner, at.task, at.artifact.ID, page)
		data.artifacts, data.next, data.err = result.Items, result.NextCursor, err
	case preview:
		artifact, err := client.GetArtifactVersion(ctx, at.owner, at.task, at.artifact.ID, at.artifact.Version)
		data.artifact, data.err = artifact, err
		if err != nil {
			return
		}
		if artifact.Size > previewLimit {
			data.body = "Preview exceeds 32 KiB. Export the exact version with shipit task artifact export."
			return
		}
		var body previewBuffer
		actual, err := client.ExportArtifact(ctx, at.owner, at.task, artifact.ID, artifact.Version, &body)
		data.err = err
		if err == nil && actual != artifact {
			data.err = tracking.ErrConflict
		}
		if data.err == nil {
			data.body = body.body.String()
			data.graph, data.graphErr = client.GetTaskRelationships(ctx, at.owner, at.task)
		}
	}
}

type previewBuffer struct{ body bytes.Buffer }

func (b *previewBuffer) Write(chunk []byte) (int, error) {
	if b.body.Len()+len(chunk) > previewLimit {
		return 0, errors.New("artifact exceeds preview limit")
	}
	return b.body.Write(chunk)
}

func (m *Model) openDetail(at detailLocation) tea.Cmd {
	if m.interactions == nil {
		return nil
	}
	// Nested views share the clock of the view that opened them.
	now := time.Now
	if len(m.details) != 0 {
		now = m.detail().now
	}
	if m.folds == nil {
		m.folds = map[foldKey]bool{}
	}
	m.details = append(m.details, detailState{detailLocation: at, now: now, folds: m.folds, flow: m.saved.flow})
	m.refreshLiveRuns(m.detail())
	return m.loadDetail()
}

func (m *Model) detail() *detailState {
	return &m.details[len(m.details)-1]
}

func (m *Model) loadDetail() tea.Cmd {
	d := m.detail()
	d.loading, d.confirmation = true, nil
	return m.fetchDetail()
}

// refreshDetail reloads the open view in place: it keeps showing the loaded
// records, tab, scroll and selection until the reply replaces the records.
func (m *Model) refreshDetail() tea.Cmd {
	cmd := m.fetchDetail()
	m.push.refreshing = m.generation
	return cmd
}

func (m *Model) fetchDetail() tea.Cmd {
	m.generation++
	generation := m.generation
	d := m.detail()
	at := d.detailLocation
	return tea.Batch(func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, detailTimeout)
		defer cancel()
		return detailLoaded{generation, readDetail(ctx, m.interactions, at)}
	}, m.listConversations(d))
}

func (m *Model) acceptDetail(msg detailLoaded) {
	if len(m.details) == 0 || msg.generation != m.generation {
		return
	}
	m.push.refreshing = 0
	d := m.detail()
	old := d.selectedID()
	d.data, d.loading = msg.detailPage, false
	d.skills = skillPreview{}
	if pending := d.pending; pending != "" {
		d.pending = ""
		if d.taskLoaded() {
			m.dispatchKey(d, pending)
		}
	}
	// A removed selection stays empty until the operator moves the cursor.
	if d.index < 0 {
		return
	}
	d.index = 0
	if d.panel == monitoring && d.entry != "" && d.data.monitoring.Schedule != nil {
		d.index = -1
		for index, job := range d.data.monitoring.Schedule.Jobs {
			if job.Notice == d.entry {
				d.index = index
				break
			}
		}
	}
	d.restoreSelection(old)
}

func (d *detailState) restoreSelection(old string) {
	if old == "" {
		return
	}
	d.index = -1
	for index := range d.itemCount() {
		if d.itemID(index) == old {
			d.index = index
			break
		}
	}
}

func (d *detailState) itemCount() int {
	switch d.panel {
	case inbox:
		return len(d.data.inbox)
	case inboxEntry:
		return len(d.data.entry.Artifacts)
	case artifacts, versions:
		return len(d.data.artifacts)
	case monitoring:
		if schedule := d.data.monitoring.Schedule; schedule != nil {
			return len(schedule.Jobs)
		}
	case native:
		return len(d.data.native.Candidates)
	case talks:
		return len(d.talkItems()) + len(d.liveRuns) + len(d.talkRunIDs(d.data.native.Candidates))
	case projectTalks:
		return len(d.talkItems())
	case summary:
		// A reload keeps the previous sections until it lands, so the
		// selected header is restored by name.
		if d.data.task.ID != "" {
			return len(d.sections())
		}
	}
	return 0
}

func (d *detailState) selectedID() string {
	if d.index < 0 || d.index >= d.itemCount() {
		return ""
	}
	return d.itemID(d.index)
}

func (d *detailState) itemID(index int) string {
	switch d.panel {
	case inbox:
		return string(d.data.inbox[index].ID)
	case inboxEntry:
		ref := d.data.entry.Artifacts[index]
		return fmt.Sprintf("%s/%d", ref.ID, ref.Version)
	case artifacts, versions:
		item := d.data.artifacts[index]
		return fmt.Sprintf("%s/%d", item.ID, item.Version)
	case monitoring:
		schedule := d.data.monitoring.Schedule
		return fmt.Sprintf("%s/%d/%d", schedule.ID, index+1, schedule.Jobs[index].Revision)
	case summary:
		return d.sections()[index].name
	case talks, projectTalks:
		if items := d.talkItems(); index < len(items) {
			return "conversation/" + items[index].Harness + "/" + items[index].ID
		}
		index -= len(d.talkItems())
		if index < len(d.liveRuns) {
			return "live/" + d.liveRuns[index].ID
		}
		return "native/" + string(d.talkRunIDs(d.data.native.Candidates)[index-len(d.liveRuns)])
	default: // native
		return string(d.data.native.Candidates[index])
	}
}

func (m *Model) detailKey(key string) tea.Cmd {
	d := m.detail()
	if d.busy {
		return nil
	}
	if d.confirmation != nil {
		return m.confirmKey(key)
	}
	returnTo := d.returnTo
	d.returnTo = ""
	sessions := m.sessionTarget(d)
	if digit := keyDigit(key); digit != 0 && d.taskLoaded() && digit <= len(sessions) {
		m.attach = numberedSessions(sessions, d.data.task.Phase)[digit-1]
		return tea.Quit
	}
	switch key {
	case "r", "x", "enter":
		if i := slices.IndexFunc(sessions, func(s sessionhost.Session) bool { return s.ID == returnTo }); key == "enter" && i >= 0 {
			m.attach = sessions[i]
			return tea.Quit
		}
		if key != "x" && (d.panel == projectTalks || d.panel == talks && d.taskLoaded()) && d.selectedID() != "" {
			return m.talkKey(d)
		}
		if key == "r" && d.panel != talks && len(sessions) > 0 {
			return m.returnKey(d, sessions)
		}
		if key == "x" && len(sessions) > 0 {
			m.endKey(d, sessions)
			return nil
		}
	}
	if d.projectSession() {
		return m.projectSessionKey(d, key)
	}
	switch key {
	case "esc":
		m.generation++
		m.details = m.details[:len(m.details)-1]
	case "r":
		return m.loadDetail()
	case "tab", "shift+tab":
		if d.panel <= talks {
			step := 1
			if key == "shift+tab" {
				step = -1
			}
			return m.showTab(d, panel((int(d.panel)+step+len(detailTabs))%len(detailTabs)))
		}
	case "v":
		// v opens the task's conversations from every task tab but
		// Artifacts, where it browses versions.
		if d.task != "" && d.panel != talks && d.panel != artifacts {
			return m.showTab(d, talks)
		}
		if !d.loading && d.data.err == nil {
			return m.openSelected(key)
		}
	case "pgup", "pgdown":
		return m.detailPageKey(key)
	case "R", "shift+r", "shift+R":
		if d.task != "" && d.taskLoaded() {
			m.openDetailMenu(d)
		}
	case "s", "c", "h":
		if d.taskLoaded() {
			m.dispatchKey(d, key)
		}
	case "g":
		// g moves from the task tabs that offer Move card.
		if _, ok := m.interactions.(cardMover); ok && d.taskLoaded() && (d.panel == summary || d.panel == preview) {
			m.openTaskMove(d)
		}
	case "space", "+", "-":
		if d.panel == summary && d.taskLoaded() {
			m.foldSection(key)
		}
	case "left", "right":
		m.scrollDetail(key, 1)
	case "up", "down":
		if d.itemCount() != 0 {
			m.selectDetail(key)
		} else {
			m.scrollDetail(key, 1)
		}
	case "a", "enter", "t", "e":
		if key == "enter" && d.panel == summary && d.taskLoaded() {
			m.foldSection(key)
		} else if !d.loading && d.data.err == nil {
			return m.openSelected(key)
		}
	}
	return nil
}

// showTab switches the task view to another tab and loads it.
func (m *Model) showTab(d *detailState, to panel) tea.Cmd {
	d.panel = to
	d.cursor, d.pages, d.data, d.scroll, d.index, d.free = "", nil, detailPage{}, 0, 0, false
	return m.loadDetail()
}

func scrollBy(scroll int, key string, step int) int {
	switch key {
	case "up", "left", "pgup":
		return max(0, scroll-step)
	default:
		return min(1<<16, scroll+step)
	}
}

func (m *Model) detailPageKey(key string) tea.Cmd {
	d := m.detail()
	end := len(d.pages) - 1
	switch {
	case key == "pgup" && end >= 0:
		d.cursor, d.pages = d.pages[end], d.pages[:end]
	case key == "pgdown" && d.data.next != "" && !d.loading:
		d.cursor, d.pages = d.data.next, append(d.pages, d.cursor)
	default:
		m.scrollDetail(key, max(1, m.height-5))
		return nil
	}
	d.data, d.scroll, d.index, d.free = detailPage{}, 0, 0, false
	return m.loadDetail()
}

func (m *Model) openSelected(key string) tea.Cmd {
	d := m.detail()
	at := detailLocation{owner: d.owner, task: d.task}
	if key == "a" {
		d.confirmation = m.actions(d)
		return nil
	}
	switch {
	case d.panel == inbox && key == "enter" && d.selectedID() != "":
		at.panel, at.entry = inboxEntry, d.data.inbox[d.index].ID
	case d.panel == inboxEntry && key == "t" && d.data.entry.TaskID != "":
		at.task = d.data.entry.TaskID
		if d.data.entry.Kind == tracking.InboxMissedTAD {
			at.panel, at.entry = monitoring, d.data.entry.ID
		}
	case d.panel == monitoring && key == "e" && d.data.monitoring.Source.QAReport.ID != "":
		ref := d.data.monitoring.Source.QAReport
		at.panel, at.artifact = preview, tracking.ArtifactVersion{ID: ref.ID, Version: ref.Version}
	case d.panel == inboxEntry && key == "enter" && d.selectedID() != "":
		ref := d.data.entry.Artifacts[d.index]
		at.panel, at.task, at.artifact = preview, d.data.entry.TaskID, tracking.ArtifactVersion{ID: ref.ID, Version: ref.Version}
	case d.selectedID() != "" && ((d.panel == artifacts || d.panel == versions) && key == "enter" || d.panel == artifacts && key == "v"):
		at.panel, at.artifact = preview, d.data.artifacts[d.index]
		if key == "v" {
			at.panel = versions
		}
	default:
		return nil
	}
	return m.openDetail(at)
}

// NativeHandoff is the immutable request emitted after explicit confirmation.
type NativeHandoff struct {
	ProjectID project.ID
	TaskID    tracking.TaskID
	Revision  uint64
	RunID     tracking.RunID
	Last      string
}

// Handoff is nonzero only after an explicit native-session confirmation.
func (m *Model) Handoff() NativeHandoff { return m.handoff }

// ReturnFromNative preserves the location and invalidates all previous evidence and inputs.
// It also ends a dispatch or a return to a running session, which record nothing.
func (m *Model) ReturnFromNative(err error, message string) {
	success := "Native session returned"
	switch {
	case m.dispatch.ProjectID != "":
		success = m.dispatch.Harness.Name() + " session ended"
	case m.attach.ID != "":
		success = sessionHarness(m.attach) + " session ended"
	case m.reopen.Conversation.ID != "":
		success = Harness(m.reopen.Conversation.Harness).Name() + " session ended"
	}
	m.handoff, m.dispatch, m.attach, m.reopen = NativeHandoff{}, Dispatch{}, sessionhost.Session{}, Reopen{}
	m.inFlight = false
	d := m.detail()
	d.busy, d.data, d.index, d.scroll, d.free = false, detailPage{}, 0, 0, false
	d.output = actionOutcome(err, success)
	if message != "" {
		d.output = message
	}
	m.resume = tea.Batch(m.loadDetail(), m.listSessions())
}
