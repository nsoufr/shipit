package tracking

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func TestFlowDefaultReadsLegacyBoltHistory(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	before, err := f.local.GetTask(owner, id)
	require(t, err)
	decisions, err := f.local.ListTaskDecisions(owner, id, PageRequest{})
	require(t, err)
	monitoring, err := f.local.InspectTAD(owner, id, "")
	require(t, err)
	events, err := f.db.Events(0, 1000)
	require(t, err)
	path := filepath.Join(t.TempDir(), "legacy.db")
	require(t, f.db.Backup(path))

	migrated := openFixture(t, path)
	local := NewLocal(migrated, func() time.Time { return f.Task.UpdatedAt })
	name, definition := (config.Config{}).Flow(owner)
	view, err := local.CurrentFlow(FlowView{ProjectID: owner, Name: name, Source: "default", Definition: definition})
	require(t, err)
	assertEqual(t, view.Definition.Names(), []string{"backlog", "shaping", "build", "qa", "ship", "tad"})
	assertEqual(t, view.Definition.Done, "ship")
	for _, phase := range view.Definition.Phases {
		if phase.Autopilot != nil || len(phase.Watchers) != 0 {
			t.Fatalf("legacy flow started automation: %+v", phase)
		}
	}
	if !view.PhaseTrusted("ship") || view.PhaseTrusted("missing") {
		t.Fatal("invalid phase trust fence")
	}
	after, err := local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, after, before)
	history, err := local.ListTaskDecisions(owner, id, PageRequest{})
	require(t, err)
	assertEqual(t, history, decisions)
	tad, err := local.InspectTAD(owner, id, "")
	require(t, err)
	assertEqual(t, tad, monitoring)
	unchanged, err := migrated.Events(0, 1000)
	require(t, err)
	assertEqual(t, unchanged, events)
}

func TestFlowCustomPlacementsAndLegacyEligibility(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	legacy := createTask(t, local, owner)
	def := flow.Definition{Phases: []flow.Phase{{Name: "intake"}, {Name: "verify"}}, Done: "verify"}
	view := FlowView{ProjectID: owner, Source: "user", Definition: def}
	_, err := local.CreateFlowTask(view, NewTask{})
	assertError(t, err, ErrInvalid)
	other := view
	other.ProjectID = projectID(94)
	_, err = local.CreateFlowTask(other, NewTask{Title: "Missing project"})
	assertError(t, err, ErrNotFound)
	card, err := local.CreateFlowTask(view, NewTask{Title: "Generic card"})
	require(t, err)
	assertEqual(t, card.Phase, Phase("intake"))
	loaded, err := local.GetTask(owner, card.ID)
	require(t, err)
	assertEqual(t, loaded, card)
	assertEqual(t, loaded.FlowCard, true)
	alt := view
	alt.Definition = flow.Definition{Phases: []flow.Phase{{Name: "backlog"}}, Done: "backlog"}
	_, err = local.CreateFlowTask(alt, NewTask{Title: "Same phase name, new workflow"})
	require(t, err)

	q := OverviewRequest{ProjectID: owner, Phase: "overview"}
	all, err := local.OverviewWithFlow(t.Context(), q, def)
	require(t, err)
	assertEqual(t, all.Matches(q), true)
	assertEqual(t, all.PhaseCounts, map[Phase]int{"overview": 3, "intake": 1, "verify": 0})
	if !slices.ContainsFunc(all.Cards, func(c OverviewCard) bool { return c.TaskID == legacy.ID && c.Phase == PhaseBacklog }) {
		t.Fatal("custom overview lost a historical card")
	}
	q.Phase = "intake"
	tab, err := local.OverviewWithFlow(t.Context(), q, def)
	require(t, err)
	assertEqual(t, tab.Matches(q), true)
	assertEqual(t, len(tab.Cards), 1)
	q.Phase = "missing"
	_, err = local.OverviewWithFlow(t.Context(), q, def)
	assertError(t, err, ErrInvalid)
	tab.Phase, tab.PhaseCounts = "missing", nil
	assertEqual(t, tab.Matches(q), false)
	q.Phase = "intake"
	tab.Phase = q.Phase
	assertEqual(t, tab.Matches(q), true)
	tab.PhaseCounts = map[Phase]int{"overview": 1, "intake": -1}
	assertEqual(t, tab.Matches(q), false)
	tab.Cards[0].Phase = "verify"
	assertEqual(t, tab.Matches(q), false)
	base, err := local.Overview(t.Context(), OverviewRequest{ProjectID: owner, Phase: PhaseBacklog})
	require(t, err)
	assertEqual(t, base.PhaseCounts[PhaseBacklog], 2)

	damageDeliveryFixture(t, db, flowNamespace, string(owner), []byte("{}"))
	_, err = local.CurrentFlow(view)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.CreateFlowTask(view, NewTask{Title: "Should not be placed"})
	assertError(t, err, store.ErrCorrupt)
	_, err = local.ReviewFlow(view, nil, "")
	assertError(t, err, store.ErrCorrupt)
}

func TestAcceptedFlowsWalkCanCancel(t *testing.T) {
	local, db := backendFixture(t)
	for i := range 10 {
		id := projectID(i + 1)
		damageDeliveryFixture(t, db, flowNamespace, string(id), []byte("{}"))
	}
	var visited []project.ID
	local.VisitAcceptedFlows(t.Context(), func(owner project.ID) { visited = append(visited, owner) })
	assertEqual(t, len(visited), 10)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	local.VisitAcceptedFlows(ctx, func(project.ID) { calls++; cancel() })
	assertEqual(t, calls, 1)
	require(t, db.Close())
	local.VisitAcceptedFlows(t.Context(), func(project.ID) { t.Fatal("closed store returned a flow") })
}

func TestFlowAcceptanceUsesOneAtomicPauseEpisode(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(70)).ID
	base := FlowView{ProjectID: owner, Name: "default", Source: "default", Definition: flow.Default()}
	dir := t.TempDir()
	path := filepath.Join(dir, flow.RepositoryFile)
	manifest := func(text string) *flow.Manifest {
		t.Helper()
		require(t, os.WriteFile(path, []byte(text), 0600))
		got, err := flow.ReadRepository(dir)
		require(t, err)
		return got
	}
	first := manifest(`{"phases":[{"name":"queue"}],"done":"queue"}`)
	base.Repository = first
	_, err := local.ReviewFlow(FlowView{ProjectID: projectID(71)}, nil, "")
	assertError(t, err, ErrNotFound)
	_, err = local.ReviewFlow(base, first, strings.Repeat("0", 64))
	assertError(t, err, ErrConflict)
	badClock := NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	_, err = badClock.ReviewFlow(base, first, first.Digest)
	assertError(t, err, ErrInvalid)
	accepted, err := local.ReviewFlow(base, first, first.Digest)
	require(t, err)
	again, err := local.ReviewFlow(base, first, "")
	require(t, err)
	assertEqual(t, again.AcceptedDigest, first.Digest)
	_, err = badClock.ReviewFlow(accepted, nil, "")
	if err == nil {
		t.Fatal("notice with invalid timestamps succeeded")
	}
	unpaused, err := local.CurrentFlow(base)
	require(t, err)
	assertEqual(t, len(unpaused.Paused), 0)
	paused, err := local.ReviewFlow(accepted, nil, "")
	require(t, err)
	assertEqual(t, paused.Paused, []string{"queue"})
	window := MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime}
	report, err := local.QueryMetrics(t.Context(), window)
	require(t, err)
	assertEqual(t, report.DonePhase, Phase("queue"))
	assertEqual(t, report.Phases[0].Phase, Phase("queue"))
	inbox, err := local.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, len(inbox.Items), 1)
	notice := inbox.Items[0]
	noticeNamespace := inboxNamespace(owner)
	noticeRaw, err := db.Get(noticeNamespace, string(notice.ID))
	require(t, err)
	damageDeliveryFixture(t, db, noticeNamespace, string(notice.ID), nil)
	second := manifest(`{"phases":[{"name":"intake"}],"done":"intake"}`)
	paused.Repository = second
	_, err = local.ReviewFlow(paused, second, second.Digest)
	assertError(t, err, ErrNotFound)
	damageDeliveryFixture(t, db, noticeNamespace, string(notice.ID), noticeRaw)
	_, err = badClock.ReviewFlow(paused, second, second.Digest)
	if err == nil {
		t.Fatal("invalid resolution time applied acceptance")
	}
	resolved, err := local.ResolveInboxEntry(owner, notice.ID, notice.Revision, InboxResolutionInput{
		Actor: "fixture operator", Disposition: InboxDismissed, Note: "Keep the prior review visible",
	})
	require(t, err)
	latest, err := local.ReviewFlow(paused, second, second.Digest)
	require(t, err)
	assertEqual(t, latest.Definition.Names(), []string{"intake"})
	entry, err := local.GetInboxEntry(owner, notice.ID)
	require(t, err)
	assertEqual(t, entry, resolved)
	record, _, err := read(db, flowNamespace, string(owner), decodeFlowAcceptance)
	require(t, err)
	stale := base
	stale.Repository = first
	_, err = local.ReviewFlow(stale, first, first.Digest)
	assertError(t, err, ErrConflict)
	current, err := local.CurrentFlow(base)
	require(t, err)
	assertEqual(t, current.AcceptedDigest, record.Manifest.Digest)

	pausedAgain, err := local.ReviewFlow(latest, nil, "")
	require(t, err)
	unresolved, err := local.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
	require(t, err)
	assertEqual(t, len(unresolved.Items), 1)
	assertEqual(t, unresolved.Items[0].ID != notice.ID, true)
	_, err = local.ReviewFlow(pausedAgain, second, second.Digest)
	require(t, err)
	cleared, err := local.GetInboxEntry(owner, unresolved.Items[0].ID)
	require(t, err)
	if cleared.Resolution == nil || cleared.Resolution.Actor != "shipit-flow" {
		t.Fatalf("acceptance did not resolve its own notice: %+v", cleared)
	}
}

func TestCorrectionFlowObservationAcrossAcceptance(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	dir := t.TempDir()
	require(t, os.WriteFile(filepath.Join(dir, flow.RepositoryFile), []byte(`{"phases":[{"name":"intake"}],"done":"intake"}`), 0600))
	manifest, err := flow.ReadRepository(dir)
	require(t, err)
	view := FlowView{ProjectID: owner, Definition: flow.Default(), Repository: manifest}
	_, err = local.ReviewFlow(view, manifest, manifest.Digest)
	require(t, err)
	current, err := local.ReviewFlow(view, manifest, "")
	require(t, err)
	assertEqual(t, current.AcceptedDigest, manifest.Digest)
}

func TestCorrectionWatcherFailureEpisode(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	task := createTask(t, local, owner)
	entries := func() []InboxEntry {
		page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
		require(t, err)
		return page.Items
	}
	created, err := local.EnsureWatcherFailure(owner, task.ID, "watch/first", "first", "first.log")
	require(t, err)
	assertEqual(t, created, true)
	created, err = local.EnsureWatcherFailure(owner, task.ID, "watch/first", "repeated", "repeat.log")
	require(t, err)
	assertEqual(t, created, false)
	assertEqual(t, len(entries()), 1)
	first := entries()[0]
	_, err = local.ResolveInboxEntry(owner, first.ID, first.Revision, InboxResolutionInput{Actor: "fixture", Disposition: InboxAcknowledged})
	require(t, err)
	created, err = local.EnsureWatcherFailure(owner, task.ID, "watch/first", "second", "second.log")
	require(t, err)
	assertEqual(t, created, true)
	assertEqual(t, len(entries()), 2)
}

func TestCorrectionStableAutopilotsDoNotWaitForWriter(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	view := FlowView{ProjectID: owner, Definition: flow.Definition{Done: "intake", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}},
	}}}
	view, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.WriteFromView(func(store.RecordView) ([]store.Change, []store.NewEvent, error) {
			close(locked)
			<-release
			return nil, nil, nil
		})
	}()
	<-locked
	defer func() { close(release); require(t, <-done) }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = local.ObserveAutopilots(ctx, view, "", 0)
	require(t, err)
}

func TestCorrectionWatcherNoticeRejectsCorruptIndex(t *testing.T) {
	local, db := backendFixture(t)
	owner := createProject(t, local, projectID(93)).ID
	task := createTask(t, local, owner)
	key := "watch/first/latest.log"
	directory := "watch/first"
	write := func(value string) {
		t.Helper()
		damageDeliveryFixture(t, db, watcherNoticeNamespace, key, []byte(value))
	}
	_, err := local.EnsureWatcherFailure(owner, task.ID, strings.Repeat("x", 33000), "fixture", "failure.log")
	assertError(t, err, store.ErrInvalid)
	write("invalid")
	_, err = local.EnsureWatcherFailure(owner, task.ID, directory, "fixture", "failure.log")
	assertError(t, err, store.ErrCorrupt)
	write(strings.Repeat("f", 32))
	_, err = local.EnsureWatcherFailure(owner, task.ID, directory, "fixture", "failure.log")
	assertError(t, err, ErrNotFound)
	notice, err := local.CreateInboxEntry(owner, InboxDraft{Kind: InboxIntegrationFailure, TaskID: task.ID, Message: "Other notice",
		Provenance: Provenance{Source: SourceUnknown, Author: "fixture"}})
	require(t, err)
	write(string(notice.ID))
	_, err = local.EnsureWatcherFailure(owner, task.ID, directory, "fixture", "failure.log")
	assertError(t, err, store.ErrCorrupt)
}
