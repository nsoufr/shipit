package tracking

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

type tadFixture struct {
	local     *Local
	db        *store.Store
	task      Task
	input     TADPlanInput
	artifacts *Artifacts
	plan      TADPlan
	schedule  TADSchedule
	now       *time.Time
}

func newTADFixture(t *testing.T) tadFixture {
	t.Helper()
	_, db, _, repository, commit, task := repositoryHandoffFixture(t)
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := repository.ProjectID
	enableEligibilityProject(t, local, owner)
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	review := releaseReviewFixture(t, local, task, commit, planArtifact(t, artifacts, task))
	task, released, err := local.RecordHumanDecisionWithSource(owner, task.ID, task.Revision, review, repository)
	require(t, err)
	input := TADPlanInput{Actor: "Fixture reviewer", Source: TADSource{ReleasePlan: review.Plan, ReleaseDecision: released.Version},
		Instructions: "Verify the dashboard signal", Environment: "production", Capability: "Read-only dashboard", Offsets: []int64{0, 10, 120}}
	plan, err := local.PublishTADPlan(owner, task.ID, task.Revision, 0, input, config.Config{})
	require(t, err)
	pull := intakeSubject(51)
	task, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, task.PR)
	require(t, err)
	task, err = local.TransitionTask(owner, task.ID, task.Revision, ReportBuildReady, pull.revision())
	require(t, err)
	next := pendingPull(pull)
	next.State, next.Merge.Revision = PRMerged, commit
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, next, nil))
	ledger := local.Reservations(reservationSettings(t, ""))
	probe := startFixtureProbe(t, ledger, owner)
	view := finishFixtureProbe(t, local, probe, fixtureDeliveryScript)
	_, err = local.AcceptProbe(owner, probe.ID, view.Token)
	require(t, err)
	launch, err := ledger.BeginDelivery(owner, task.ID, pull.Pull)
	require(t, err)
	require(t, local.StartDelivery(launch.Attempt))
	// The plan retained its shaping authority across the first PR publication.
	now = now.Add(30 * time.Second)
	result := DeliveryResult{State: DeliveryDeployed, Revision: commit, DeploymentID: "fixture-rollout",
		ActualAt: fixtureTime, Evidence: []string{"confirmed"}}
	require(t, local.FinishDelivery(launch.Attempt, true, "", &result))
	waiting, err := local.InspectTAD(owner, task.ID, "")
	require(t, err)
	assertEqual(t, waiting.BlockedReason, "Confirmed delivery is awaiting scheduling.")
	require(t, local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	materialized, err := local.InspectTAD(owner, task.ID, "")
	require(t, err)
	if materialized.Schedule == nil || materialized.Schedule.PlanVersion != plan.Version ||
		materialized.Schedule.Jobs[0].State != TADMissed || materialized.Schedule.Jobs[2].State != TADScheduled {
		t.Fatalf("released plan did not follow initial delivery: %+v", materialized)
	}
	return tadFixture{local: local, db: db, task: task, input: input, artifacts: artifacts, plan: plan,
		schedule: *materialized.Schedule, now: &now}
}

func (f tadFixture) decide(window int, in TADDecisionInput) (TADDecision, error) {
	return f.local.DecideTAD(f.task.ProjectID, f.task.ID, f.schedule.ID, window, in)
}

func (f tadFixture) publish() (TADPlan, error) {
	return f.local.PublishTADPlan(f.task.ProjectID, f.task.ID, f.task.Revision, f.plan.Version, f.input, config.Config{})
}

func (f tadFixture) inspect() (TADView, error) {
	return f.local.InspectTAD(f.task.ProjectID, f.task.ID, "")
}

func tadRaw(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require(t, err)
	return raw
}

func TestTADMutationFencesAndConcurrentDecisions(t *testing.T) {
	f := newTADFixture(t)
	input := TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: f.schedule.Jobs[0].Revision}
	_, err := f.local.InspectTAD("invalid", f.task.ID, "")
	assertError(t, err, ErrInvalid)
	_, err = f.decide(0, input)
	assertError(t, err, ErrInvalid)
	past := input
	past.Action, past.At = TADReschedule, *f.now
	_, err = f.decide(1, past)
	assertError(t, err, ErrInvalid)
	_, err = f.local.DecideTAD(f.task.ProjectID, f.task.ID, strings.Repeat("f", 32), 1, input)
	assertError(t, err, ErrConflict)
	open := input
	open.Revision = f.schedule.Jobs[2].Revision
	_, err = f.decide(3, open)
	assertError(t, err, ErrTransition)
	_, err = f.local.ListTADDecisions(f.task.ProjectID, f.task.ID, f.schedule.ID, 8, PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = f.local.ListTADDecisions(f.task.ProjectID, f.task.ID, f.schedule.ID, 9, PageRequest{})
	assertError(t, err, ErrInvalid)
	_, err = f.local.ListTADDecisions(f.task.ProjectID, f.task.ID, strings.Repeat("e", 32), 1, PageRequest{})
	assertError(t, err, ErrNotFound)

	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, err := f.decide(1, input)
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	require(t, b)
	assertError(t, a, ErrConflict)
	history, err := f.local.ListTADDecisions(f.task.ProjectID, f.task.ID, f.schedule.ID, 1, PageRequest{})
	require(t, err)
	assertEqual(t, len(history.Items), 1)
	damageDeliveryFixture(t, f.db, tadDecisions(f.task.ProjectID, f.task.ID, f.schedule.ID, 1), versionKey(1), []byte("{}"))
	_, err = f.local.ListTADDecisions(f.task.ProjectID, f.task.ID, f.schedule.ID, 1, PageRequest{})
	assertError(t, err, store.ErrCorrupt)

	control, err := f.local.PauseProjectExecution(f.task.ProjectID, 1, "Pause")
	require(t, err)
	_, err = f.publish()
	assertError(t, err, ErrTransition)
	_, err = f.local.EnableProjectExecution(f.task.ProjectID, control.Revision, "Resume")
	require(t, err)
	f.input.Environment = "unconfirmed staging"
	second, err := f.publish()
	require(t, err)
	view, err := f.inspect()
	require(t, err)
	assertEqual(t, view.Schedule.PlanVersion, second.Version)
	assertEqual(t, view.Schedule.Gaps, []string{"The approved deployment evidence does not cover the monitoring environment."})
	entry, err := f.local.GetInboxEntry(f.task.ProjectID, f.schedule.Jobs[1].Notice)
	require(t, err)
	if entry.Resolution == nil || entry.Resolution.Note != "Superseded monitoring schedule." {
		t.Fatalf("obsolete missed window remained actionable: %+v", entry)
	}
	_, err = f.decide(2, TADDecisionInput{Action: TADSkip, Actor: "Fixture", Revision: f.schedule.Jobs[1].Revision})
	assertError(t, err, ErrConflict)
}

func TestTADLedgerRecordFailuresKeepPreviousIntent(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	key := buildIndexKey(owner, id)
	input := TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: f.schedule.Jobs[0].Revision}
	for _, tc := range []struct {
		name, ns, key         string
		new                   []byte
		read, publish, decide bool
	}{
		{"task", taskNamespace(owner), string(id), []byte("{}"), true, true, true},
		{"project control", executionNamespace, string(owner), []byte("{}"), true, true, true},
		{"plan head", tadPlanHeads, key, []byte("{}"), true, true, true},
		{"plan source", decisionNamespace(owner, id), versionKey(f.input.Source.ReleaseDecision), nil, true, true, true},
		{"released artifact head", historyNamespace("artifacts", owner, id), string(f.task.Plan.ArtifactID), nil, true, true, true},
		{"released artifact version", artifactVersionNamespace(owner, id, f.task.Plan.ArtifactID), versionKey(f.task.Plan.Version), []byte("{}"), true, true, true},
		{"schedule pointer", tadActive, key, []byte("broken"), true, true, true},
		{"schedule body", tadSchedules(owner, id), f.schedule.ID, []byte("{}"), true, true, true},
		{"plan body", tadPlans(owner, id), versionKey(f.plan.Version), []byte("{}"), true, true, true},
		{"current receipt", taskDelivery, key, []byte("{}"), true, true, true},
		{"missed notice", inboxNamespace(owner), string(f.schedule.Jobs[0].Notice), nil, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := f.db.Get(tc.ns, tc.key)
			require(t, err)
			damageDeliveryFixture(t, f.db, tc.ns, tc.key, tc.new)
			defer damageDeliveryFixture(t, f.db, tc.ns, tc.key, before)
			if tc.read {
				_, err = f.inspect()
				assertError(t, err, store.ErrCorrupt)
			}
			if tc.publish {
				_, err = f.publish()
				assertError(t, err, store.ErrCorrupt)
			}
			if tc.decide {
				_, err = f.decide(1, input)
				assertError(t, err, store.ErrCorrupt)
			}
			if tc.name != "missed notice" {
				assertError(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}), store.ErrCorrupt)
			}
		})
	}
	view, err := f.inspect()
	require(t, err)
	assertEqual(t, view.Schedule, &f.schedule)
	clock := *f.now
	*f.now = f.plan.At.Add(-time.Second)
	_, err = f.publish()
	assertError(t, err, ErrInvalid)
	*f.now = clock
	noSource := createTask(t, f.local, owner)
	_, err = f.local.PublishTADPlan(owner, noSource.ID, noSource.Revision, 0, TADPlanInput{Actor: "Fixture"}, config.Config{})
	assertError(t, err, ErrTransition)

	different := f.schedule
	different.Anchor = different.Anchor.Add(-time.Second)
	different.Jobs = append([]TADJob{}, different.Jobs...)
	for i := range different.Jobs {
		different.Jobs[i].Due = different.Jobs[i].Due.Add(-time.Second)
	}
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), f.schedule.ID, tadRaw(t, different))
	_, err = f.inspect()
	assertError(t, err, store.ErrCorrupt)
	different = f.schedule
	different.Source.ReleaseDecision++
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), f.schedule.ID, tadRaw(t, different))
	_, err = f.inspect()
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), f.schedule.ID, tadRaw(t, f.schedule))

	row, err := deliveryRecord[deliveryReceipt](f.db, taskDelivery, key)
	require(t, err)
	badReceipt := row
	badReceipt.Subject.Task = taskID(87)
	damageDeliveryFixture(t, f.db, taskDelivery, key, tadRaw(t, badReceipt))
	_, err = f.inspect()
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, taskDelivery, key, tadRaw(t, row))
	damageDeliveryFixture(t, f.db, taskDelivery, "invalid-key", tadRaw(t, row))
	assertError(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}), store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, taskDelivery, "invalid-key", nil)

	parent := createTask(t, f.local, owner)
	require(t, f.local.AttachTask(owner, parent.ID, id))
	_, err = f.decide(1, input)
	assertError(t, err, ErrConflict)
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	view, err = f.inspect()
	require(t, err)
	assertEqual(t, view.Schedule.Jobs[0].State, TADSuperseded)
}

func TestTADFaultedWindowAndNoticeLeaveVersionsUntouched(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	old := f.schedule
	different := old
	different.Jobs = append([]TADJob{}, old.Jobs...)
	different.Jobs[2].Revision = math.MaxUint64
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), old.ID, tadRaw(t, different))
	*f.now = f.now.Add(5 * time.Minute)
	assertError(t, f.local.ReconcileTAD(t.Context(), *f.now, config.Config{}), store.ErrCorrupt)
	_, err := f.publish()
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), old.ID, tadRaw(t, old))

	// If the wall clock steps back after an inbox read, the receipt preserves
	// notice history while the decision and intent use the actual request time.
	entry, err := f.local.AcknowledgeInboxEntry(owner, old.Jobs[0].Notice, 1, "Audit reader")
	require(t, err)
	*f.now = f.now.Add(-time.Second)
	d, err := f.decide(1, TADDecisionInput{Action: TADRun, Actor: "Operator", Revision: old.Jobs[0].Revision})
	require(t, err)
	assertEqual(t, d.DecidedAt, *f.now)
	resolved, err := f.local.GetInboxEntry(owner, entry.ID)
	require(t, err)
	assertEqual(t, resolved.UpdatedAt, entry.UpdatedAt)
	assertEqual(t, resolved.Resolution.Revision, uint64(3))

	bad := old
	bad.Jobs = append([]TADJob{}, old.Jobs...)
	for _, state := range []TADState{"unknown", TADMissed} {
		bad.Jobs[0].State, bad.Jobs[0].Revision = state, 0
		if state == "unknown" {
			bad.Jobs[0].Revision = 1
		}
		damageDeliveryFixture(t, f.db, tadSchedules(owner, id), old.ID, tadRaw(t, bad))
		_, err = f.inspect()
		assertError(t, err, store.ErrCorrupt)
	}
	bad.ID = ""
	if bad.Valid() {
		t.Fatal("unbound schedule ID was accepted")
	}
}

func TestTADSourceRejectsCorruptOrUnreviewedExternalRequirements(t *testing.T) {
	f := newDeliveryFixture(t)
	owner := projectID(1)
	pull := intakeSubject(77)
	task, err := f.local.CreateExternalReview(owner, NewTask{Title: "Legacy review"}, pull.revision())
	require(t, err)
	view, err := f.local.InspectTAD(owner, task.ID, "")
	require(t, err)
	assertEqual(t, view.Source, TADSource{})
	snapshot, err := f.local.IntakeExternalReview(t.Context(), owner, PRSource{Subject: pull, Context: scm.PullContext{Title: "Context"}})
	require(t, err)
	view, err = f.local.InspectTAD(owner, task.ID, "")
	require(t, err)
	assertEqual(t, view.Source, TADSource{}) // Linked context requires an explicit source selection.
	merge := pendingPull(pull)
	merge.State, merge.Merge.Revision = PRMerged, f.merge
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, merge, nil))
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull.Pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	view, err = f.local.InspectTAD(owner, task.ID, "")
	require(t, err)
	assertEqual(t, view.Schedule.Gaps[0], "Matching pinned PR context is unavailable.")
	damageDeliveryFixture(t, f.db, intakeSourceNamespace(owner), snapshot.Current.ID, []byte("{}"))
	_, err = f.local.InspectTAD(owner, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, intakeNamespace(owner), fmt.Sprint(pull.Pull.Number), []byte("{}"))
	_, err = f.local.InspectTAD(owner, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, qaBaselineNamespace+".latest", buildIndexKey(owner, task.ID), []byte("run_missing"))
	_, err = f.local.InspectTAD(owner, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
}

func TestTADSetupAndClockFaultsAreExplicit(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	clock := *f.now
	*f.now = f.plan.At.Add(time.Second)
	_, err := f.publish()
	assertError(t, err, ErrInvalid)
	*f.now = time.Date(10000, 1, 2, 0, 0, 0, 0, time.UTC)
	assertError(t, f.local.ReconcileTAD(t.Context(), *f.now, config.Config{}), ErrInvalid)
	*f.now = clock
	view, err := f.inspect()
	require(t, err)
	assertEqual(t, view.Schedule, &f.schedule)

	inconsistent := f.task
	inconsistent.DecisionVersion = 0
	_, err = readTADSource(f.db, inconsistent)
	assertError(t, err, store.ErrCorrupt)
	_, err = f.artifacts.AppendArtifact(owner, id, f.task.Plan.ArtifactID, ArtifactDraft{Title: "Unreleased amendment"}, strings.NewReader("Unreleased instructions"))
	require(t, err)
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	view, err = f.inspect()
	require(t, err)
	assertEqual(t, view.Source, f.input.Source)
	assertEqual(t, view.Schedule, &f.schedule)
	for _, job := range f.schedule.Jobs[:2] {
		notice, err := f.local.GetInboxEntry(owner, job.Notice)
		require(t, err)
		assertEqual(t, notice.Resolution, (*InboxResolution)(nil))
	}
	job := f.schedule.Jobs[0]
	requested, err := f.decide(1, TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: job.Revision})
	require(t, err)
	assertEqual(t, requested.DueAt, job.Due)
	assertEqual(t, requested.IntentAt, *f.now)
	parent, err := f.local.CreateExternalReview(owner, NewTask{Title: "Legacy review"}, PRRevision{Identity: "legacy-scm", Revision: "head"})
	require(t, err)
	legacy, err := f.local.InspectTAD(owner, parent.ID, "")
	require(t, err)
	assertEqual(t, legacy.Source, TADSource{})
}

func TestTADReleaseSourceDoesNotAuthorizeNewSubjectOrDecision(t *testing.T) {
	t.Run("new PR generation", func(t *testing.T) {
		f := newTADFixture(t)
		owner, id := f.task.ProjectID, f.task.ID
		task, err := f.local.GetTask(owner, id)
		require(t, err)
		head := task.PR
		head.Revision = strings.Repeat("f", 40)
		_, err = f.local.UpdatePRRevision(owner, id, task.Revision, head)
		require(t, err)
		job := f.schedule.Jobs[0]
		_, err = f.decide(1, TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: job.Revision})
		assertError(t, err, ErrConflict)
		require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
		historical, err := f.local.InspectTAD(owner, id, f.schedule.ID)
		require(t, err)
		assertEqual(t, historical.Source, f.input.Source)
		assertEqual(t, historical.Schedule.Jobs[0].State, TADSuperseded)
		assertEqual(t, historical.Schedule.Jobs[0].Due, job.Due)
	})

	t.Run("new stop decision", func(t *testing.T) {
		f := newTADFixture(t)
		owner, id := f.task.ProjectID, f.task.ID
		task, err := f.local.GetTask(owner, id)
		require(t, err)
		_, _ = decide(t, f.local, task, Stop, task.Plan)
		job := f.schedule.Jobs[0]
		_, err = f.decide(1, TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: job.Revision})
		assertError(t, err, ErrTransition)
		require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
		historical, err := f.local.InspectTAD(owner, id, f.schedule.ID)
		require(t, err)
		assertEqual(t, historical.Source, f.input.Source)
		assertEqual(t, historical.Schedule.Jobs[0].State, TADSuperseded)
		assertEqual(t, historical.Schedule.Jobs[0].Due, job.Due)
	})
}

func TestTADConfirmedDeliveryAfterReleaseWithdrawalHasSetupGap(t *testing.T) {
	f := newTADFixture(t)
	owner, id := f.task.ProjectID, f.task.ID
	task, err := f.local.GetTask(owner, id)
	require(t, err)
	task, withdrawal := decide(t, f.local, task, ReturnToShaping, task.Plan)
	assertEqual(t, task.Plan, PlanVersion{})

	// The same deployed PR can be confirmed again for the new decision.
	// Its previous monitoring authority is no longer current.
	prior, err := readDeliveryAttempt(f.db, f.schedule.Attempt)
	require(t, err)
	*f.now = f.now.Add(time.Second)
	launch, err := f.local.Reservations(reservationSettings(t, "")).BeginDelivery(owner, id, prior.Subject.Pull)
	require(t, err)
	assertEqual(t, launch.Attempt.Subject.Decision, withdrawal.Version)
	require(t, f.local.StartDelivery(launch.Attempt))
	require(t, f.local.FinishDelivery(launch.Attempt, true, "", prior.Result))
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))

	view, err := f.inspect()
	require(t, err)
	assertEqual(t, view.Source, TADSource{})
	assertEqual(t, view.Schedule.Attempt, launch.Attempt.ID)
	assertEqual(t, view.Schedule.PlanVersion, uint64(0))
	assertEqual(t, view.Schedule.Jobs[0].State, TADSetupGap)
	assertEqual(t, view.Schedule.Gaps, []string{
		"A released shaping plan is unavailable.",
		"Reviewed monitoring instructions are missing.",
		"The monitoring environment is unspecified.",
		"The required monitoring capability is unspecified.",
	})
	_, err = f.decide(1, TADDecisionInput{Action: TADRun, Actor: "Fixture", Revision: f.schedule.Jobs[0].Revision})
	assertError(t, err, ErrConflict)
}
