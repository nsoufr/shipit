package tracking

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

const reviewStatus Status = "em_revisao"

func TestPhaseStatusHistorySurvivesRemovalAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phase-status.db")
	db := openFixture(t, path)
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := createProject(t, local, projectID(1)).ID
	view := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
	view.Definition.Phases[3].Statuses = []string{"queued", string(reviewStatus), "complete"}
	active, err := local.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	assertEqual(t, active.Problem, "")
	task, err := local.CreateFlowTask(active, NewTask{Title: "Review status", Phase: PhaseQA})
	require(t, err)

	run := RunID("run_" + strings.Repeat("a", 32))
	input := CardUpdate{Status: reviewStatus, Phase: PhaseBuild, Actor: "reviewer", Summary: "Pending review", RunID: run}
	before, err := db.Events(0, 100)
	require(t, err)
	_, err = local.UpdateCard(active, task.ID, task.Revision, input, true)
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateCard(active, task.ID, task.Revision, CardUpdate{Status: reviewStatus, Phase: PhaseBuild, Actor: "operator"}, false)
	assertError(t, err, ErrInvalid)
	unchanged, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, unchanged, before)
	marker, err := db.Get(cardRunNamespace(owner, task.ID), string(run))
	require(t, err)
	assertEqual(t, marker, nil)

	input.Phase = ""
	now = now.Add(30 * time.Second)
	waiting, err := local.UpdateCard(active, task.ID, task.Revision, input, true)
	require(t, err)
	assertEqual(t, waiting.Task.Status, reviewStatus)
	assertEqual(t, waiting.Audit.ReportedStatus, reviewStatus)
	assertEqual(t, waiting.Audit.PreviousStatus, StatusQueued)
	require(t, local.FinishCardRun(owner, task.ID, run, task.Revision, false))

	remove := view
	remove.Definition = flow.Default()
	remove.Definition.Phases[3].Statuses = []string{"queued", "complete"}
	blocked, err := local.ObserveUserFlow(t.Context(), remove, true)
	require(t, err)
	if !strings.Contains(blocked.Problem, "qa") || !strings.Contains(blocked.Problem, string(reviewStatus)) || !strings.Contains(blocked.Problem, string(task.ID)) {
		t.Fatalf("blocked activation gave no useful diagnostic: %q", blocked.Problem)
	}
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return now })
	blocked, err = local.ObserveUserFlow(t.Context(), remove, true)
	require(t, err)
	assertEqual(t, blocked.Definition.Phases[3].Statuses, view.Definition.Phases[3].Statuses)
	for _, phase := range []Phase{PhaseQA, "overview"} {
		q := OverviewRequest{ProjectID: owner, Phase: phase}
		board, err := local.OverviewWithFlow(t.Context(), q, blocked.Definition)
		require(t, err)
		assertEqual(t, board.Matches(q), true)
		assertEqual(t, board.Cards[0].Status, reviewStatus)
	}
	now = now.Add(90 * time.Second)
	input.Phase, input.DestinationStatus, input.RunID = PhaseBuild, StatusQueued, ""
	released, err := local.UpdateCard(remove, task.ID, waiting.Task.Revision, input, true)
	require(t, err)
	assertEqual(t, released.Audit.PreviousStatus, reviewStatus)
	assertEqual(t, released.Audit.ReportedStatus, reviewStatus)
	assertEqual(t, released.Task.Status, StatusQueued)
	removed, err := local.ObserveUserFlow(t.Context(), remove, true)
	require(t, err)
	assertEqual(t, removed.Problem, "")
	require(t, db.Close())
	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return now })
	_, err = local.UpdateCard(active, task.ID, released.Task.Revision, CardUpdate{Status: reviewStatus, Phase: PhaseQA, Actor: "operator"}, false)
	assertError(t, err, ErrInvalid)
	now = now.Add(time.Second)
	r, err := local.QueryMetricsWithFlow(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime, To: now}, flow.Default())
	require(t, err)
	assertEqual(t, r.CaughtUp, true)
	assertEqual(t, r.HistoryGaps, uint64(0))
	assertEqual(t, r.Phases[3].StatusSeconds[reviewStatus], 90.0)
	assertEqual(t, r.Phases[3].StatusSeconds[StatusQueued], 30.0)
	assertEqual(t, r.Phases[3].Throughput, uint64(1))
	assertEqual(t, r.LeadTime.Samples, uint64(0))
	body, err := json.Marshal(r)
	require(t, err)
	if !strings.Contains(string(body), `"em_revisao":90`) || !strings.Contains(FormatMetrics(r), "em_revisao 90.000s") {
		t.Fatalf("metrics lost historical status: %s", body)
	}
	daily, err := local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Timezone: "UTC", Date: now.Format(time.DateOnly)}, flow.Default())
	require(t, err)
	assertEqual(t, daily.Metrics.Phases[3].StatusSeconds[reviewStatus], 90.0)
}

func TestPhaseStatusRemovalFencesConcurrentMove(t *testing.T) {
	l, _ := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	original := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
	original.Definition.Phases[3].Statuses = []string{"queued", string(reviewStatus)}
	_, err := l.ObserveUserFlow(t.Context(), original, true)
	require(t, err)
	card, err := l.CreateFlowTask(original, NewTask{Title: "Racing task", Phase: PhaseQA})
	require(t, err)
	next := original
	next.Definition = flow.Default()
	next.Definition.Phases[3].Statuses = []string{"queued"}

	start := make(chan struct{})
	move := make(chan error, 1)
	type activation struct {
		view FlowView
		err  error
	}
	activated := make(chan activation, 1)
	go func() {
		<-start
		_, err := l.UpdateCard(original, card.ID, card.Revision, CardUpdate{Phase: PhaseQA, Status: reviewStatus, Actor: "operator"}, false)
		move <- err
	}()
	go func() {
		<-start
		v, err := l.ObserveUserFlow(t.Context(), next, true)
		activated <- activation{v, err}
	}()
	close(start)
	moved, result := <-move, <-activated
	require(t, result.err)
	switch {
	case moved == nil:
		if !strings.Contains(result.view.Problem, string(card.ID)) {
			t.Fatalf("movement committed without blocking activation: %+v", result.view)
		}
	case result.view.Problem == "":
		assertError(t, moved, ErrInvalid)
	default:
		t.Fatalf("both valid operations failed: %v, %s", moved, result.view.Problem)
	}
}

func TestPhaseStatusRemovalFencesHeldRun(t *testing.T) {
	f := interruptedAutopilot(t, true)
	view := FlowView{ProjectID: f.task.ProjectID, Name: "review", Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "shaping", Statuses: []string{"queued", "running", "failed", "blocked", "complete", string(reviewStatus)},
			Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex"}}}, Done: "shaping",
	}}
	// Adding statuses to an already active phase with the explicit reserved
	// list is staged once the claim releases. An untouched status list can
	// be activated while preserving the run's full set of possible outcomes.
	view.Definition.Phases[0].Statuses = append(view.Definition.Phases[0].Statuses, "waiting_for_user")
	_, err := f.local.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	view.Definition.Phases[0].Statuses = []string{"queued", "running", "failed", "blocked", "complete", "waiting_for_user"}
	refused, err := f.local.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	if !strings.Contains(refused.Problem, string(f.claim.ID)) || !strings.Contains(refused.Problem, string(reviewStatus)) {
		t.Fatalf("active claim did not fence status removal: %+v", refused)
	}
	input := releaseInput(f)
	input.ResolveInbox = true
	calls := 0
	_, _, err = f.local.ReleaseInterruptedClaim(f.task.ProjectID, f.task.ID, f.task.Revision, input, clearCheck(t, &calls))
	require(t, err)
	applied, err := f.local.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	assertEqual(t, applied.Problem, "")
}

func TestPhaseStatusUpgradeRetainsLegacyPlacement(t *testing.T) {
	l, db := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	legacy := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
	card, err := l.CreateFlowTask(legacy, NewTask{Title: "Existing wait", Phase: PhaseQA})
	require(t, err)
	placed, err := l.UpdateCard(legacy, card.ID, card.Revision, CardUpdate{Phase: PhaseQA, Status: StatusWaitingForUser, Actor: "operator"}, false)
	require(t, err)
	view := legacy
	view.Definition = flow.Default()
	view.Definition.Phases[3].Statuses = []string{"queued", "em_revisao"}
	view.Definition.Phases[3].StatusStyles = map[string]flow.StatusStyle{"em_revisao": {Icon: "◷"}}
	view.Definition.Phases[3].Watchers = []flow.Watcher{
		{Script: "watch", Interval: "10s", Statuses: []string{"em_revisao"}},
		{Script: "watch-default", Interval: "10s", Statuses: []string{"queued"}},
	}
	blocked, err := l.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	assertEqual(t, blocked.Definition.AllowsStatus("qa", "waiting_for_user"), true)
	require(t, blocked.Definition.Validate())
	assertEqual(t, len(blocked.Definition.Phases[3].Watchers), 1)
	if !strings.Contains(blocked.Problem, string(card.ID)) {
		t.Fatalf("missing upgrade diagnostic: %+v", blocked)
	}
	_, err = l.UpdateCard(blocked, card.ID, placed.Task.Revision, CardUpdate{Phase: PhaseQA, Status: StatusQueued, Actor: "operator"}, false)
	require(t, err)
	applied, err := l.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	assertEqual(t, applied.Problem, "")
	reloaded := NewLocal(db, l.now)
	recovered, err := reloaded.ObserveUserFlow(t.Context(), FlowView{ProjectID: owner, Name: "default", Source: "default", Definition: flow.Default()}, false)
	require(t, err)
	assertEqual(t, recovered.Definition, view.Definition)
	assertEqual(t, recovered.Problem, InvalidUserFlow)
	_, conditions, err := reloaded.FlowSource(legacy)
	require(t, err)
	assertEqual(t, len(conditions), 2)
	assertEqual(t, conditions[0].Namespace, flowNamespace)
	assertEqual(t, conditions[1].Namespace, userFlowNamespace)
	events, err := db.Events(0, 100)
	require(t, err)
	_, err = reloaded.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	replayed, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, replayed, events)
	builtIn := FlowView{ProjectID: owner, Name: "default", Source: "default", Definition: flow.Default()}
	_, err = reloaded.ObserveUserFlow(t.Context(), builtIn, true)
	require(t, err)
	current, err := reloaded.CurrentFlow(view)
	require(t, err)
	assertEqual(t, current.Source, "default")
	assertEqual(t, current.Definition, builtIn.Definition)

}

func TestPhaseStatusFencesCorruptPlacementSources(t *testing.T) {
	for _, scenario := range []string{"user", "task", "reservation head", "reservation index"} {
		t.Run(scenario, func(t *testing.T) {
			l, db := backendFixture(t)
			owner := createProject(t, l, projectID(1)).ID
			view := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
			view.Definition.Phases[3].Statuses = []string{"queued", string(reviewStatus)}
			card, err := l.CreateFlowTask(view, NewTask{Title: "Card", Phase: PhaseQA})
			require(t, err)
			var ns, key string
			data := []byte("{}")
			switch scenario {
			case "user":
				ns, key = userFlowNamespace, string(owner)
			case "task":
				ns, key = taskNamespace(owner), string(card.ID)
			case "reservation head":
				ns, key = reservationHeadNamespace, reservationHeadKey
			case "reservation index":
				ns, key = reservationActiveNamespace, reservationActiveKey(owner, card.ID)
				data = []byte("not-a-claim")
			}
			damageDeliveryFixture(t, db, ns, key, data)
			_, err = l.ObserveUserFlow(t.Context(), view, true)
			assertError(t, err, store.ErrCorrupt)
			if scenario == "user" {
				_, _, err = l.FlowSource(view)
				assertError(t, err, store.ErrCorrupt)
				_, err = l.OverviewWithFlow(t.Context(), OverviewRequest{ProjectID: owner, Phase: "overview"}, view.Definition)
				assertError(t, err, store.ErrCorrupt)
				_, err = l.CreateFlowTask(view, NewTask{Title: "Fail closed"})
				assertError(t, err, store.ErrCorrupt)
				assertError(t, checkAutopilot(db, owner, autopilotClaim{Phase: PhaseQA}), store.ErrCorrupt)
				assertError(t, l.FinishCardRun(owner, card.ID, RunID("run_"+strings.Repeat("a", 32)), card.Revision, true), store.ErrCorrupt)
			}
		})
	}
}

func TestPhaseStatusLaunchRejectsStaleManualPhase(t *testing.T) {
	l, db := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	view := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
	view.Definition.Phases[3].Statuses = []string{"queued", string(reviewStatus)}
	_, err := l.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	assertError(t, checkAutopilot(db, owner, autopilotClaim{Phase: PhaseQA}), ErrConflict)
}

func TestPhaseStatusRemovalScansLaterTasks(t *testing.T) {
	l, db := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	next := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Default()}
	next.Definition.Phases[3].Statuses = []string{"queued"}
	var changes []store.Change
	for i := 1; i <= MaxPageSize+1; i++ {
		task, _ := newTaskRecord(owner, NewTask{Title: "Existing task"}, Task{FlowCard: true, Phase: PhaseQA, Status: StatusQueued}, "task.created", fixtureTime)
		task.ID = taskID(i)
		if i == MaxPageSize+1 {
			task.Status = StatusWaitingForUser
		}
		change, err := trackingChange(taskNamespace(owner), string(task.ID), task)
		require(t, err)
		changes = append(changes, change)
	}
	require(t, db.Write(changes, []store.NewEvent{{Namespace: "fixture"}}))
	got, err := l.ObserveUserFlow(t.Context(), next, true)
	require(t, err)
	if !strings.Contains(got.Problem, string(taskID(MaxPageSize+1))) {
		t.Fatalf("later task missed: %q", got.Problem)
	}
}

func TestPhaseStatusRemovalRacesRunAdmission(t *testing.T) {
	l, _ := backendFixture(t)
	owner := createProject(t, l, projectID(1)).ID
	enableEligibilityProject(t, l, owner)
	phase := flow.Phase{Name: "qa", Statuses: []string{"queued", "running", "failed", "blocked", "complete", string(reviewStatus)},
		Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}}
	original := FlowView{ProjectID: owner, Name: "review", Source: "user", Definition: flow.Definition{Phases: []flow.Phase{phase}, Done: "qa"}}
	registered, err := l.ObserveUserFlow(t.Context(), original, true)
	require(t, err)
	old, err := l.ObserveAutopilots(t.Context(), registered, "", 0)
	require(t, err)
	task, err := l.CreateFlowTask(old, NewTask{Title: "Queued work"})
	require(t, err)
	waiting, err := l.UpdateCard(old, task.ID, task.Revision, CardUpdate{Phase: PhaseQA, Status: reviewStatus, Actor: "fixture"}, false)
	require(t, err)
	claim, _, err := l.SelectAutopilot(old, "qa")
	require(t, err)
	assertEqual(t, claim.ID, "")
	_, err = l.UpdateCard(old, task.ID, waiting.Task.Revision, CardUpdate{Phase: PhaseQA, Status: StatusQueued, Actor: "fixture"}, false)
	require(t, err)
	next := original
	next.Definition = flow.Definition{Phases: []flow.Phase{{Name: "qa", Statuses: []string{"queued", "complete"}}}, Done: "qa"}

	begin := make(chan struct{})
	admitted := make(chan error, 1)
	type activation struct {
		view FlowView
		err  error
	}
	activated := make(chan activation, 1)
	go func() {
		<-begin
		_, _, err := l.SelectAutopilot(old, "qa")
		admitted <- err
	}()
	go func() {
		<-begin
		result, err := l.ObserveUserFlow(t.Context(), next, true)
		activated <- activation{result, err}
	}()
	close(begin)
	claimErr, result := <-admitted, <-activated
	require(t, result.err)
	if claimErr == nil {
		if !strings.Contains(result.view.Problem, "claim") {
			t.Fatalf("activation raced past the committed claim: %+v", result.view)
		}
	} else {
		assertError(t, claimErr, ErrConflict)
		assertEqual(t, result.view.Problem, "")
	}
}

func TestPhaseStatusRepositoryAcceptanceFailsClosedOnDamagedUsage(t *testing.T) {
	file := t.TempDir()
	require(t, os.WriteFile(filepath.Join(file, flow.RepositoryFile),
		[]byte(`{"phases":[{"name":"qa","statuses":["queued","complete"]}],"done":"qa"}`), 0600))
	candidate, err := flow.ReadRepository(file)
	require(t, err)
	for _, test := range []string{"user record", "task record"} {
		t.Run(test, func(t *testing.T) {
			l, db := backendFixture(t)
			owner := createProject(t, l, projectID(1)).ID
			namespace, key := userFlowNamespace, string(owner)
			if test == "task record" {
				task := createTask(t, l, owner)
				namespace, key = taskNamespace(owner), string(task.ID)
			}
			damageDeliveryFixture(t, db, namespace, key, []byte("{}"))
			view := FlowView{ProjectID: owner, Name: "default", Source: "default", Definition: flow.Default(), Repository: candidate}
			_, err := l.ReviewFlow(view, candidate, candidate.Digest)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestPhaseStatusPrerequisiteWriteRejectsRemovedAutopilot(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(57)
	enableReservations(t, local, owner)
	phase := flow.Phase{Name: "intake", Statuses: []string{"queued", "running", "failed", "blocked"},
		Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "off"}}
	view := FlowView{ProjectID: owner, Name: "fixture", Source: "user",
		Definition: flow.Definition{Phases: []flow.Phase{phase, {Name: "ship"}}, Done: "ship"}}
	_, err := local.ObserveUserFlow(t.Context(), view, true)
	require(t, err)
	card, err := local.CreateFlowTask(view, NewTask{Title: "Dependent"})
	require(t, err)
	prerequisite, err := local.CreateFlowTask(view, NewTask{Title: "Unmet", Phase: "ship"})
	require(t, err)
	require(t, local.AddDependency(owner, card.ID, prerequisite.ID))
	require(t, local.ensureDependencyPlacements())

	next := view
	phase.Autopilot, phase.Statuses = nil, []string{"queued"}
	next.Definition.Phases = []flow.Phase{phase, {Name: "ship"}}
	current, err := local.ObserveUserFlow(t.Context(), next, true)
	require(t, err)
	assertEqual(t, current.Problem, "")
	assertError(t, local.reconcilePrerequisiteCard(t.Context(), view, card, prerequisiteRule(view.Definition), fixtureTime), ErrConflict)
	got, err := local.GetTask(owner, card.ID)
	require(t, err)
	assertEqual(t, got.Status, StatusQueued)
	assertEqual(t, got.Revision, card.Revision)

	require(t, db.Write([]store.Change{{Namespace: userFlowNamespace, Key: string(owner), Value: []byte("bad")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	assertError(t, local.reconcilePrerequisiteCard(t.Context(), view, card, prerequisiteRule(view.Definition), fixtureTime), store.ErrCorrupt)
}
