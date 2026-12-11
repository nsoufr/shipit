package overview

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type interactionReader struct {
	daemon.Client
	task func(context.Context, project.ID, tracking.TaskID) (tracking.Task, error)
}

func (r interactionReader) GetTask(ctx context.Context, owner project.ID, id tracking.TaskID) (tracking.Task, error) {
	return r.task(ctx, owner, id)
}

func TestBoardOpensCanonicalTaskDetails(t *testing.T) {
	const id tracking.TaskID = "visible-external-review"
	reader := interactionReader{task: func(_ context.Context, projectID project.ID, taskID tracking.TaskID) (tracking.Task, error) {
		if projectID != owner || taskID != id {
			t.Fatalf("loaded wrong task %s/%s", projectID, taskID)
		}
		return tracking.Task{ProjectID: owner, ID: id, Title: "External review", OriginalReport: "Original report",
			Revision: 7, Phase: tracking.PhaseQA, Status: tracking.StatusFailed, ExternalReview: true}, nil
	}}
	m := New(t.Context(), reader, owner, false)
	m.selection.phase = 5
	m.save(loaded{location: m.selection, board: tracking.OverviewSnapshot{Cards: []tracking.OverviewCard{
		{TaskID: id, Status: tracking.StatusComplete, Title: "Delivered review"},
	}}})
	cmd := key(m, tea.KeyEnter, 0)
	if cmd == nil {
		t.Fatal("Enter on a displayed delivery did not request its canonical task")
	}
	apply(m, cmd)
	contains(t, visible(m), "External review")
	contains(t, visible(m), "qa")
	key(m, tea.KeyEscape, 0)
	if m.card != id || m.selection.phase != 5 {
		t.Fatalf("return changed board location: %+v/%s", m.selection, m.card)
	}
}

type interactionFixture struct {
	interactionReader
	value       tracking.Task
	graph       daemon.RelationshipSnapshot
	comment     tracking.Comment
	artifact    tracking.ArtifactVersion
	history     tracking.HumanDecision
	monitor     tracking.TADView
	status      tracking.NativeStatus
	item        tracking.InboxEntry
	err         error
	graphErr    error
	exportBody  string
	exportMeta  tracking.ArtifactVersion
	artifactErr error
	requests    []tracking.PageRequest
	writes      []intent
	writeErr    error
	noEntries   bool
}

func newInteractionFixture(t *testing.T) *interactionFixture {
	t.Helper()
	f := &interactionFixture{
		value: tracking.Task{ProjectID: owner, ID: "task-1", Revision: 4, Phase: tracking.PhaseShaping, Status: tracking.StatusWaitingForUser,
			Title: "Original task", OriginalReport: "Original report text", Description: "Changed scope"},
		graph:    daemon.RelationshipSnapshot{GraphRevision: strings.Repeat("b", 64)},
		artifact: tracking.ArtifactVersion{ID: "evidence", Version: 2, Title: "QA evidence \x1b]", Size: 8, SHA256: strings.Repeat("a", 64)},
		comment:  tracking.Comment{ID: "comment", Body: "first\nsecond\u202esafe"},
		history: tracking.HumanDecision{Action: tracking.Repair, Version: 2, PRSource: "intake-ref", Handoff: &tracking.ImplementationHandoff{
			ReleaseReview: tracking.ReleaseReview{SourceCommit: strings.Repeat("a", 40)},
		}},
		item: tracking.InboxEntry{ProjectID: owner, ID: "inbox-1", Revision: 3, InboxDraft: tracking.InboxDraft{
			Kind: tracking.InboxFindings, Message: "Findings message", TaskID: "task-1", ActionHint: "Never execute this hint",
			Artifacts: []tracking.InboxArtifactRef{{ID: "evidence", Version: 2}},
		}},
		exportBody: "evidence",
	}
	f.exportMeta = f.artifact
	f.task = func(_ context.Context, scope project.ID, id tracking.TaskID) (tracking.Task, error) {
		if scope != owner || id != f.value.ID {
			t.Fatalf("wrong task scope %s/%s", scope, id)
		}
		return f.value, f.err
	}
	return f
}

func (f *interactionFixture) GetTaskRelationships(context.Context, project.ID, tracking.TaskID) (daemon.RelationshipSnapshot, error) {
	return f.graph, f.graphErr
}

func (f *interactionFixture) ListComments(_ context.Context, _ project.ID, _ tracking.TaskID, request tracking.PageRequest) (tracking.Page[tracking.Comment], error) {
	f.requests = append(f.requests, request)
	if request.Cursor != "" {
		return tracking.Page[tracking.Comment]{}, f.err
	}
	return tracking.Page[tracking.Comment]{Items: []tracking.Comment{f.comment}, NextCursor: "next-comments"}, f.err
}

func (f *interactionFixture) ListArtifacts(context.Context, project.ID, tracking.TaskID, tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error) {
	return tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{f.artifact}}, f.err
}

func (f *interactionFixture) ListArtifactVersions(context.Context, project.ID, tracking.TaskID, tracking.ArtifactID, tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error) {
	return tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{f.artifact}}, f.err
}

func (f *interactionFixture) GetArtifactVersion(context.Context, project.ID, tracking.TaskID, tracking.ArtifactID, uint64) (tracking.ArtifactVersion, error) {
	return f.artifact, f.artifactErr
}

func (f *interactionFixture) ExportArtifact(_ context.Context, _ project.ID, _ tracking.TaskID, _ tracking.ArtifactID, _ uint64, dst io.Writer) (tracking.ArtifactVersion, error) {
	_, err := io.WriteString(dst, f.exportBody)
	return f.exportMeta, errors.Join(err, f.err)
}

func (f *interactionFixture) ListTaskDecisions(context.Context, project.ID, tracking.TaskID, tracking.PageRequest) (tracking.Page[tracking.HumanDecision], error) {
	return tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{f.history}}, f.err
}

func (f *interactionFixture) InspectTAD(context.Context, project.ID, tracking.TaskID, string) (tracking.TADView, error) {
	return f.monitor, f.err
}

func (f *interactionFixture) NativeStatus(context.Context, project.ID, tracking.TaskID) (tracking.NativeStatus, error) {
	return f.status, f.err
}

func (f *interactionFixture) ListInboxEntries(context.Context, project.ID, tracking.InboxFilter, tracking.PageRequest) (tracking.Page[tracking.InboxEntry], error) {
	if f.noEntries {
		return tracking.Page[tracking.InboxEntry]{}, nil
	}
	return tracking.Page[tracking.InboxEntry]{Items: []tracking.InboxEntry{f.item}}, f.err
}

func (f *interactionFixture) GetInboxEntry(context.Context, project.ID, tracking.InboxID) (tracking.InboxEntry, error) {
	return f.item, f.err
}

func (f *interactionFixture) RecordHumanDecision(_ context.Context, projectID project.ID, taskID tracking.TaskID, rev uint64, input tracking.DecisionInput) (daemon.DecisionReceipt, error) {
	f.writes = append(f.writes, intent{at: detailLocation{owner: projectID, task: taskID}, revision: rev, decision: input})
	return daemon.DecisionReceipt{}, f.writeErr
}

func (f *interactionFixture) AcknowledgeInboxEntry(_ context.Context, projectID project.ID, id tracking.InboxID, rev uint64, actor string) (tracking.InboxEntry, error) {
	f.writes = append(f.writes, intent{at: detailLocation{owner: projectID, entry: id}, revision: rev, read: true,
		resolution: tracking.InboxResolutionInput{Actor: actor}})
	return f.item, f.writeErr
}

func (f *interactionFixture) ResolveInboxEntry(_ context.Context, projectID project.ID, id tracking.InboxID, rev uint64, input tracking.InboxResolutionInput) (tracking.InboxEntry, error) {
	f.writes = append(f.writes, intent{at: detailLocation{owner: projectID, entry: id}, revision: rev, resolution: input})
	return f.item, f.writeErr
}

func (f *interactionFixture) DecideTAD(_ context.Context, projectID project.ID, taskID tracking.TaskID, schedule string, window int, input tracking.TADDecisionInput) (tracking.TADDecision, error) {
	f.writes = append(f.writes, intent{at: detailLocation{owner: projectID, task: taskID}, schedule: schedule, window: window, tad: input})
	return tracking.TADDecision{}, f.writeErr
}

func enterText(m *Model, s string) {
	for _, r := range s {
		_, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func TestDetailEvidencePagesAndExplicitPreview(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 50, 160
	at := detailLocation{owner: owner, task: f.value.ID}
	apply(m, m.openDetail(at))
	contains(t, visible(m), f.value.Description)
	// Summary shows the short graph revision; Release subjects keep it whole.
	contains(t, visible(m), "none · graph "+f.graph.GraphRevision[:idWidth])
	f.graphErr = errors.New("secret unverified graph")
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Relationship evidence unavailable")
	apply(m, key(m, tea.KeyTab, 0))
	contains(t, visible(m), "secondsafe")
	contains(t, visible(m), "More records on PgDn")
	apply(m, key(m, tea.KeyPgDown, 0))
	contains(t, visible(m), "No records on this page")
	apply(m, key(m, tea.KeyPgUp, 0))
	if !reflect.DeepEqual(f.requests, []tracking.PageRequest{{Limit: 8}, {Cursor: "next-comments", Limit: 8}, {Limit: 8}}) {
		t.Fatalf("bad pagination: %+v", f.requests)
	}
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyUp, 0)
	key(m, tea.KeyPgUp, 0)
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyLeft, 0)
	apply(m, key(m, tea.KeyTab, 0))
	contains(t, visible(m), "QA evidence  ]")
	apply(m, key(m, 'v', 0))
	contains(t, visible(m), "Artifact versions")
	apply(m, key(m, tea.KeyEnter, 0))
	contains(t, visible(m), "Verified preview")
	contains(t, visible(m), f.artifact.SHA256)
	assertOnlyStyles(t, m.View().Content)
	if len(f.writes) != 0 {
		t.Fatalf("preview changed workflow or emitted a control: %q %+v", m.View().Content, f.writes)
	}
	f.exportMeta.Version++
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Evidence changed")
	f.exportMeta = f.artifact
	f.exportBody = strings.Repeat("x", previewLimit+1)
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Evidence unavailable or unverified")
	f.artifact.Size = previewLimit + 1
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Metadata only")
	contains(t, visible(m), "Preview exceeds")
	key(m, tea.KeyEscape, 0)
	key(m, tea.KeyEscape, 0)
	apply(m, key(m, tea.KeyTab, 0))
	contains(t, visible(m), "Decision    2 · repair")
	contains(t, visible(m), "Source      commit "+strings.Repeat("a", 40))
	contains(t, visible(m), "PR source   intake-ref")
	key(m, 'a', 0)
	contains(t, visible(m), "Open the task summary")
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEscape, 0)
	f.err = daemon.ErrUnavailable
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Daemon disconnected")
	if key(m, 'a', 0) != nil || m.detail().confirmation != nil {
		t.Fatal("actions survived an unavailable read")
	}
	if got := evidenceText("tab\t\u2029\u200d" + strings.Repeat("x", previewLimit+1)); !strings.Contains(got, "[Text truncated]") ||
		strings.ContainsAny(got, "\t\u2029") || !strings.Contains(got, "\u200d") {
		t.Fatal("provider content was not safely bounded")
	}
}

func TestInboxDetailsKeepImmutableEvidenceAndIndependentDecisions(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	f.noEntries = true
	apply(m, key(m, 'i', 0))
	contains(t, visible(m), "No inbox entries")
	f.noEntries = false
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "● Findings message")
	contains(t, visible(m), "findings · open")
	cmd := key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEscape, 0)
	apply(m, cmd)
	if len(m.details) != 1 || m.detail().panel != inbox {
		t.Fatal("late entry reply replaced inbox")
	}
	apply(m, key(m, tea.KeyEnter, 0))
	contains(t, visible(m), f.item.ActionHint)
	apply(m, key(m, tea.KeyEnter, 0))
	contains(t, visible(m), "Verified preview")
	key(m, tea.KeyEscape, 0)
	apply(m, key(m, 't', 0))
	contains(t, visible(m), f.value.Title)
	key(m, tea.KeyEscape, 0)
	key(m, 'a', 0)
	contains(t, visible(m), "Acknowledge read")
	key(m, tea.KeyEnter, 0)
	enterText(m, "reader")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	contains(t, visible(m), "Decision recorded")
	if len(f.writes) != 1 || !f.writes[0].read || f.writes[0].resolution.Actor != "reader" {
		t.Fatalf("read lost exact actor or became resolution: %+v", f.writes)
	}
	f.writes = nil
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	enterText(m, "replaced")
	key(m, 'u', tea.ModCtrl)
	enterText(m, "actorxx")
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyBackspace, 0)
	key(m, tea.KeyEnter, 0)
	enterText(m, "exact note")
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyPgDown, 0)
	key(m, tea.KeyPgUp, 0)
	contains(t, visible(m), "actor")
	f.writeErr = daemon.ErrUncertainWrite
	submit := key(m, 'y', 0)
	if key(m, 'y', 0) != nil || key(m, tea.KeyEscape, 0) != nil {
		t.Fatal("decision was reentrant")
	}
	apply(m, apply(m, submit))
	contains(t, visible(m), "Outcome uncertain")
	want := intent{at: detailLocation{owner: owner, entry: f.item.ID}, revision: 3,
		resolution: tracking.InboxResolutionInput{Actor: "actor", Note: "exact note", Disposition: tracking.InboxDismissed}}
	if !reflect.DeepEqual(f.writes, []intent{want}) {
		t.Fatalf("displayed resolution lost its audit fields or repeated: %+v", f.writes)
	}
	f.item.Read = &tracking.InboxRead{Actor: "reader"}
	f.item.Resolution = &tracking.InboxResolution{InboxResolutionInput: want.resolution}
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Read        by reader")
	contains(t, visible(m), "dismissed by actor")
	key(m, 'a', 0)
	if len(m.detail().confirmation.items) != 0 {
		t.Fatal("resolved inbox offered another decision")
	}
}

func TestDecisionMenuUsesCanonicalSubjects(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	at := detailLocation{owner: owner, task: f.value.ID}
	f.value.PR = tracking.PRRevision{Identity: "owner/repo#7", Revision: strings.Repeat("c", 40)}
	f.value.Phase, f.value.Status = tracking.PhaseQA, tracking.StatusFailed
	f.value.Delivery = tracking.DeliveryOutcome{State: tracking.DeliveryDeployed, DeploymentID: "exact production", Evidence: "Proof"}
	f.value.ExternalReview = true
	// Delivery follows the reports, so keep the whole Summary on screen.
	m.height = 60
	apply(m, m.openDetail(at))
	contains(t, visible(m), "External PR review")
	// The delivery section is below the pinned dispatch panel's fold.
	key(m, tea.KeyPgDown, 0)
	contains(t, visible(m), "exact production")
	key(m, tea.KeyPgUp, 0)
	key(m, 'a', 0)
	if got := m.detail().confirmation.items; len(got) != 2 || got[0].decision.Action != tracking.Stop || got[1].move == nil {
		t.Fatalf("an external review offered implementation: %+v", got)
	}
	key(m, tea.KeyEscape, 0)
	f.value.ExternalReview = false
	f.value.Delivery.Aggregate = true
	f.value.Plan = tracking.PlanVersion{ArtifactID: "released", Version: 6}
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Aggregate delivery")
	key(m, 'a', 0)
	items := m.detail().confirmation.items
	if len(items) != 4 || items[0].decision.Action != tracking.Repair || items[1].decision.Action != tracking.ReturnToShaping ||
		items[2].decision.Action != tracking.Stop || items[3].move == nil {
		t.Fatalf("wrong decision menu: %+v", items)
	}
	key(m, tea.KeyEnter, 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter a nonempty actor")
	enterText(m, "reviewer")
	key(m, tea.KeyEnter, 0)
	f.writeErr = tracking.ErrConflict
	apply(m, apply(m, key(m, 'y', 0)))
	want := tracking.DecisionInput{Action: tracking.Repair, PR: f.value.PR, Plan: f.value.Plan, Actor: "reviewer"}
	if len(f.writes) != 1 || f.writes[0].revision != f.value.Revision || f.writes[0].decision != want {
		t.Fatalf("repair did not retain reviewed subjects: %+v", f.writes)
	}
	contains(t, visible(m), "Subject changed")
	f.value.Stopped = true
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Task stopped")
	// A stopped task is not a dead end: it can return to shaping. Its
	// confirmed delivery rules out marking it done outside Shipit.
	key(m, 'a', 0)
	if got := m.detail().confirmation.items; len(got) != 2 || got[0].decision.Action != tracking.ReturnToShaping || got[1].move == nil {
		t.Fatalf("stopped task actions = %+v", got)
	}
}

func TestMissedMonitoringSelectsExactNoticeAndWindow(t *testing.T) {
	f := newInteractionFixture(t)
	f.item.Kind = tracking.InboxMissedTAD
	due := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	f.monitor = tracking.TADView{TaskID: f.value.ID, TaskRevision: f.value.Revision, PlanVersion: 6, ExecutionGap: "Special condition",
		Source: tracking.TADSource{PRSource: "source", QARun: "qa-run", QAReport: tracking.InboxArtifactRef{ID: f.artifact.ID, Version: f.artifact.Version}},
		Schedule: &tracking.TADSchedule{ID: "schedule", Source: tracking.TADSource{PRSource: "schedule-source"}, DeploymentID: "deployment", Gaps: []string{"test gap"}, Jobs: []tracking.TADJob{
			{Due: due, Intent: due, State: tracking.TADSkipped, Revision: 2},
			{Due: due, Intent: due, State: tracking.TADMissed, Revision: 4, Notice: f.item.ID},
		}}, Attempts: []tracking.TADAttempt{{RunID: "proof-run", Window: 1, ObservedAt: due, Reason: "source proof",
			Evidence: &tracking.InboxArtifactRef{ID: "proof", Version: 1}}},
	}
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 40, 150
	apply(m, m.openDetail(detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID}))
	key(m, 'a', 0)
	if got := m.detail().confirmation.items; len(got) != 1 || !got[0].read {
		t.Fatalf("missed window can be resolved through the inbox: %+v", got)
	}
	key(m, tea.KeyEscape, 0)
	apply(m, key(m, 't', 0))
	contains(t, visible(m), "› Window 2")
	contains(t, visible(m), "QA source")
	contains(t, visible(m), "Source      PR schedule-source")
	contains(t, visible(m), "Setup gap")
	contains(t, visible(m), "Evidence    native proof/1")
	apply(m, key(m, 'e', 0))
	contains(t, visible(m), "Verified preview")
	key(m, tea.KeyEscape, 0)
	f.monitor.Schedule.Gaps = nil
	apply(m, key(m, 'r', 0))
	key(m, tea.KeyUp, 0)
	key(m, 'a', 0)
	if len(m.detail().confirmation.items) != 0 {
		t.Fatal("an unrelated or nonmissed window became actionable")
	}
	key(m, tea.KeyEscape, 0)
	key(m, tea.KeyDown, 0)
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	enterText(m, "operator")
	key(m, tea.KeyEnter, 0)
	enterText(m, "tomorrow")
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter a date and time")
	enterText(m, "operator")
	key(m, tea.KeyEnter, 0)
	enterText(m, "2026-12-09T10:00:00-03:00")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	want := tracking.TADDecisionInput{Actor: "operator", Action: tracking.TADReschedule, Revision: 4, At: due.Add(4 * time.Hour)}
	if got := f.writes; len(got) != 1 || got[0].tad != want || got[0].schedule != "schedule" || got[0].window != 2 ||
		got[0].at.task != f.value.ID {
		t.Fatalf("reschedule did not preserve exact subject and timestamp: %+v", got)
	}
	f.monitor.BlockedReason = "Current monitoring is blocked"
	f.monitor.Schedule.Source = tracking.TADSource{ReleasePlan: tracking.PlanVersion{ArtifactID: "plan", Version: 1}, ReleaseDecision: 2}
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), f.monitor.BlockedReason)
	contains(t, visible(m), "Source      release plan/1")
	f.monitor.TaskRevision--
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Evidence changed")
}

func TestNativeReviewAndReturnRetainExactRun(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 40, 150
	at := detailLocation{owner: owner, task: f.value.ID, panel: native}
	apply(m, m.openDetail(at))
	contains(t, visible(m), "No verified continuation")
	f.status = tracking.NativeStatus{TaskID: f.value.ID, Candidates: []tracking.RunID{"first", "second"}, MoreCandidates: true}
	f.status.Last = &tracking.NativeSession{AttemptID: "attempt", State: tracking.NativeLaunchIntended}
	apply(m, key(m, 'r', 0))
	contains(t, visible(m), "Native ownership is held")
	contains(t, visible(m), "More runs")
	key(m, 'a', 0)
	if len(m.detail().confirmation.items) != 0 {
		t.Fatal("held native ownership offered a launch")
	}
	key(m, tea.KeyEscape, 0)
	f.status.Last.State = tracking.NativeExited
	apply(m, key(m, 'r', 0))
	key(m, tea.KeyDown, 0)
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'x', 0)
	if m.Handoff().RunID != "" {
		t.Fatal("reviewing native continuation granted launch")
	}
	_ = key(m, 'y', 0)
	want := NativeHandoff{ProjectID: owner, TaskID: f.value.ID, Revision: f.value.Revision, RunID: "second", Last: "attempt"}
	if got := m.Handoff(); got != want {
		t.Fatalf("native request lost exact selection: %+v", got)
	}
	f.status.Candidates = []tracking.RunID{"different"}
	m.ReturnFromNative(daemon.ErrNativeReply, "")
	contains(t, visible(m), "Outcome uncertain")
	contains(t, visible(m), "Loading current evidence")
	if m.Handoff().RunID != "" {
		t.Fatal("return would replay launch")
	}
	loaded := m.Init()().(tea.BatchMsg)
	apply(m, loaded[0])
	contains(t, visible(m), "Run different")
	m.ReturnFromNative(tracking.ErrNativeBusy, "")
	contains(t, visible(m), "Native ownership is held")
	m.ReturnFromNative(daemon.ErrNativeTerminal, "Foreground terminal unavailable")
	contains(t, visible(m), "Foreground terminal unavailable")
}

func TestReleaseRequiresAnExplicitReviewedPreview(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.height, m.width = 30, 150
	at := detailLocation{owner: owner, task: f.value.ID, artifact: f.artifact, panel: preview}
	f.artifactErr = tracking.ErrNotFound
	apply(m, m.openDetail(at))
	contains(t, visible(m), "Evidence changed")
	f.artifactErr = nil
	f.value.Split = tracking.SplitOrigin{ParentID: "parent", SharedPlan: tracking.PlanVersion{ArtifactID: "shared", Version: 2}}
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	// The Summary shortens the graph revision; the reviewed subject does not.
	if subject := m.detail().confirmation.items[0].subject; !strings.HasSuffix(subject, " · graph "+f.graph.GraphRevision) {
		t.Fatalf("release subject lost the full graph revision: %q", subject)
	}
	_, _ = m.Update(tea.PasteMsg{Content: "reviewer\x1b"})
	key(m, tea.KeyEnter, 0)
	enterText(m, "a")
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "Enter the full reviewed source commit")
	enterText(m, "reviewer")
	key(m, tea.KeyEnter, 0)
	commit := strings.Repeat("a", 40)
	enterText(m, commit)
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	want := tracking.DecisionInput{Action: tracking.Release, Actor: "reviewer",
		Plan:   tracking.PlanVersion{ArtifactID: f.artifact.ID, Version: f.artifact.Version},
		Review: tracking.ReleaseReview{SourceCommit: commit, GraphRevision: f.graph.GraphRevision}}
	if len(f.writes) != 1 || f.writes[0].decision != want {
		t.Fatalf("release lost immutable plan and source: %+v", f.writes)
	}
	key(m, tea.KeyEscape, 0)
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	contains(t, visible(m), "Split from  parent")
}

func TestDetailFailuresAndMissingSelectionRemainReadOnly(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	apply(m, m.openDetail(detailLocation{owner: owner, panel: inbox}))
	_, _ = m.Update(refreshTick{})
	_, cmd := m.Update(actionResult{})
	if cmd != nil || len(f.writes) != 0 {
		t.Fatal("unexpected receipt triggered a write")
	}
	f.item.ID = "replacement"
	apply(m, key(m, 'r', 0))
	if m.detail().index != -1 || key(m, tea.KeyEnter, 0) != nil {
		t.Fatal("refresh silently selected another entry")
	}
	f.noEntries = true
	apply(m, key(m, 'r', 0))
	f.noEntries, f.err = false, daemon.ErrUnavailable
	apply(m, key(m, 'r', 0))
	f.err = nil
	for range 2 {
		apply(m, key(m, 'r', 0))
		if m.detail().selectedID() != "" || key(m, tea.KeyEnter, 0) != nil {
			t.Fatal("refresh silently selected another entry after removal")
		}
	}
	key(m, tea.KeyDown, 0)
	apply(m, key(m, 'r', 0))
	if m.detail().selectedID() != "replacement" || key(m, tea.KeyEnter, 0) == nil {
		t.Fatal("explicitly selected replacement did not remain selected")
	}
	key(m, tea.KeyEscape, 0)
	key(m, tea.KeyEscape, 0)
	f.err = daemon.ErrUnavailable
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	contains(t, visible(m), "Daemon disconnected")
	f.err = nil
	f.writeErr = daemon.ErrUnavailable
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	_, _ = m.Update(tea.PasteMsg{Content: strings.Repeat("a", 257)})
	if got := m.detail().confirmation.text; len(got) != 256 {
		t.Fatalf("unbounded actor input: %d bytes", len(got))
	}
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	contains(t, visible(m), "Reconnect and review current evidence")
	f.writeErr = tracking.ErrTransition
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	enterText(m, "actor")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	contains(t, visible(m), "Action denied or failed")
	apply(m, key(m, tea.KeyTab, tea.ModShift))
	contains(t, visible(m), "No verified continuation")
	if result := key(m, 'q', 0); result == nil {
		t.Fatal("detail quit key was ignored")
	}
	reader := fakeReader{}
	if model := New(t.Context(), reader, owner, false); key(model, 'i', 0) != nil {
		t.Fatal("legacy reader unexpectedly exposed inbox commands")
	}
}

func TestDecisionPRSubjectsEscapeTerminalFormattingAndPreserveAuthority(t *testing.T) {
	f := newInteractionFixture(t)
	original := tracking.PRRevision{Identity: "owner/\u202erepo#7", Revision: "head\u2069ref"}
	if !original.Valid() {
		t.Fatal("fixture has to pass the native PR subject validator")
	}
	f.value.PR = original
	m := New(t.Context(), f, owner, false)
	m.width, m.height = 150, 30
	apply(m, m.openDetail(detailLocation{owner: owner, task: f.value.ID}))
	assertEscaped := func() {
		t.Helper()
		view := visible(m)
		if c := m.detail().confirmation; c != nil && c.chosen {
			// The confirmation box wraps the subject; reassemble its exact characters.
			view = boxSubject(t, detailScreen(m), confirmationWidth)
			if view != c.items[c.index].subject {
				t.Fatalf("confirmation changed the subject: %q", view)
			}
		}
		if strings.ContainsAny(m.View().Content, "\u202e\u2069") || !strings.Contains(view, `"owner/\u202erepo#7"`) ||
			!strings.Contains(view, `"head\u2069ref"`) {
			t.Fatalf("unsafe or incomplete PR subject: %q", view)
		}
	}
	assertEscaped()
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	assertEscaped()
	enterText(m, "operator")
	key(m, tea.KeyEnter, 0)
	apply(m, apply(m, key(m, 'y', 0)))
	if len(f.writes) != 1 || f.writes[0].decision.PR != original {
		t.Fatalf("rendering changed the submitted PR identity: %+v", f.writes)
	}
	f.value.PR.Identity = strings.Repeat("o", 4097)
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	if items := m.detail().confirmation.items; len(items) != 1 || items[0].move == nil {
		t.Fatal("oversized PR subject must offer only the position change")
	}
	contains(t, visible(m), "inspect it with the task CLI")
}
