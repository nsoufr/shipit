package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

func TestTADSchedulingUsesOnlyVerifiedDeliveryAndPinnedPlan(t *testing.T) {
	local, db, artifacts, repository, _, parent := repositoryHandoffFixture(t)
	now := fixtureTime
	local = NewLocal(db, func() time.Time { return now })
	owner := repository.ProjectID
	enableEligibilityProject(t, local, owner)
	subject := intakeSubject(18)
	source := PRSource{Subject: subject, Context: scm.PullContext{Title: "Outside work", Body: "Unreviewed: use an arbitrary unsafe production command."}}
	intake, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	task := intake.Task
	reservations := local.Reservations(reservationSettings(t, ""))
	qa := qaLedger{local: local, db: db, artifacts: artifacts, task: task, ledger: reservations,
		spec: QABaselineSpec{Route: config.Route{Harness: config.Codex}, Repository: repository, Subject: subject}}
	completed, _ := qa.completeBaseline(t)
	baseline, err := readQABaseline(db, owner, completed.BaselineRun)
	require(t, err)
	baselineLatest, baselineKey := qaBaselineNamespace+".latest", buildIndexKey(owner, task.ID)
	// Model the QA context becoming available only after deployment. Restore
	// the same production-authored QA index after the setup-gap assertions.
	damageDeliveryFixture(t, db, baselineLatest, baselineKey, nil)
	task, err = local.GetTask(owner, task.ID)
	require(t, err)
	merge := pendingPull(subject)
	merge.State, merge.Merge.Revision = PRMerged, strings.Repeat("e", 40)
	require(t, local.RecordPRObservation(t.Context(), task, PRObservation{}, merge, nil))
	require(t, local.AttachTask(owner, task.ID, parent.ID))

	settings := config.Config{}
	sweep := func(cutoff time.Time) {
		t.Helper()
		require(t, local.ReconcileTAD(t.Context(), cutoff, settings))
	}
	show := func(schedule string) TADView {
		t.Helper()
		view, err := local.InspectTAD(owner, task.ID, schedule)
		require(t, err)
		if !view.Valid() {
			t.Fatalf("invalid monitoring view: %+v", view)
		}
		return view
	}
	sweep(now)
	assertEqual(t, show("").Schedule, (*TADSchedule)(nil))
	assertEqual(t, show("").BlockedReason, "Current task subject has no confirmed delivery.")
	assertEqual(t, show("").Source.PRSource, intake.Current.ID)

	run := startFixtureProbe(t, reservations, owner)
	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeReady, "", fixtureProbeCandidate(fixtureDeliveryScript), "child-reaped-group-absent")
	require(t, err)
	probe, err := local.ShowProbe(owner, run.ID)
	require(t, err)
	_, err = local.AcceptProbe(owner, run.ID, probe.Token)
	require(t, err)
	launch, err := reservations.BeginDelivery(owner, task.ID, subject.Pull)
	require(t, err)
	require(t, local.StartDelivery(launch.Attempt))
	result := DeliveryResult{State: DeliveryDeployed, Revision: merge.Merge.Revision, DeploymentID: "controller-1", Evidence: []string{"exact rollout"}}
	require(t, local.FinishDelivery(launch.Attempt, true, "", &result))
	sweep(time.Time{})
	setup := show("").Schedule
	assertEqual(t, setup.Attempt, launch.Attempt.ID)
	assertEqual(t, setup.Offsets, []int64{0, 3600, 86400})
	assertEqual(t, setup.Jobs[0].State, TADSetupGap)
	assertEqual(t, setup.AnchorSource, "first_confirmed_observation")
	assertEqual(t, setup.Anchor, setup.ConfirmedAt)
	assertEqual(t, len(setup.Gaps), 4)
	assertEqual(t, show("").Plan, (*TADPlan)(nil))
	parentView, err := local.InspectTAD(owner, parent.ID, "")
	require(t, err)
	assertEqual(t, parentView.Schedule, (*TADSchedule)(nil))
	parentRecord, err := local.GetTask(owner, parent.ID)
	require(t, err)
	assertEqual(t, parentRecord.Delivery.Aggregate, true)

	// A user can retain a sourced plan even while QA context is missing.
	input := TADPlanInput{Actor: "Reviewer", Source: show("").Source, Instructions: "Verify old response is absent.", Environment: "production", Capability: "Read-only dashboard"}
	now = now.Add(5 * time.Second)
	plan, err := local.PublishTADPlan(owner, task.ID, task.Revision, 0, input, settings)
	require(t, err)
	assertEqual(t, plan.Version, uint64(1))
	assertEqual(t, show("").Schedule.Jobs[0].State, TADSetupGap)
	assertEqual(t, show("").Schedule.Gaps, []string{"Matching QA evidence is unavailable."})
	assertEqual(t, show(setup.ID).Schedule.Jobs[0].State, TADSuperseded)
	_, err = local.PublishTADPlan(owner, task.ID, task.Revision, 0, input, settings)
	assertError(t, err, ErrConflict)

	before, err := db.Events(0, 1000)
	require(t, err)
	invalid := input
	invalid.Checks = []TADCheck{}
	_, invalidErr := local.PublishTADPlan(owner, task.ID, task.Revision, plan.Version, invalid, settings)
	after, err := db.Events(0, 1000)
	require(t, err)
	assertError(t, invalidErr, ErrInvalid)
	assertEqual(t, after, before)
	assertEqual(t, show("").Plan, &plan)

	// The stored baseline is exact context and establishes no final QA verdict.
	raw := tadRaw(t, baseline)
	damageDeliveryFixture(t, db, baselineLatest, baselineKey, []byte(baseline.RunID))
	assertEqual(t, show("").Source.QARun, baseline.RunID)
	qaReportNS := artifactVersionNamespace(owner, task.ID, baseline.Report.ID)
	reportRaw, err := db.Get(qaReportNS, versionKey(baseline.Report.Version))
	require(t, err)
	damageDeliveryFixture(t, db, qaReportNS, versionKey(baseline.Report.Version), nil)
	_, err = local.InspectTAD(owner, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, db, qaReportNS, versionKey(baseline.Report.Version), reportRaw)
	runsNS := runNamespace(owner)
	runRaw, err := db.Get(runsNS, string(baseline.RunID))
	require(t, err)
	damageDeliveryFixture(t, db, runsNS, string(baseline.RunID), nil)
	_, err = local.InspectTAD(owner, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, db, runsNS, string(baseline.RunID), runRaw)
	differentBase := baseline
	differentBase.Subject.Base.SHA = strings.Repeat("f", 40)
	damageDeliveryFixture(t, db, qaBaselineNamespace, string(baseline.RunID), tadRaw(t, differentBase))
	assertEqual(t, show("").Source.QARun, RunID(""))
	damageDeliveryFixture(t, db, qaBaselineNamespace, string(baseline.RunID), raw)
	sweep(time.Time{}) // Superseded version-zero setup must never reactivate.
	assertEqual(t, show("").Schedule.Jobs[0].State, TADSuperseded)
	_, err = local.PublishTADPlan(owner, task.ID, task.Revision, 1, input, settings)
	assertError(t, err, ErrConflict)
	input.Source = show("").Source
	input.Offsets = []int64{0, 10, 20}
	plan, err = local.PublishTADPlan(owner, task.ID, task.Revision, 1, input, settings)
	require(t, err)
	schedule := show("").Schedule
	assertEqual(t, schedule.PlanVersion, plan.Version)
	assertEqual(t, schedule.Offsets, input.Offsets)
	assertEqual(t, schedule.Jobs[0].State, TADMissed)
	assertEqual(t, schedule.Jobs[1].State, TADScheduled)
	firstNotice, err := local.GetInboxEntry(owner, schedule.Jobs[0].Notice)
	require(t, err)
	assertEqual(t, firstNotice.Kind, InboxMissedTAD)
	_, err = local.ResolveInboxEntry(owner, firstNotice.ID, firstNotice.Revision, InboxResolutionInput{Actor: "Reader", Disposition: InboxDismissed})
	require(t, err)
	assertEqual(t, show("").Schedule.Jobs[0].State, TADMissed)
	decide := func(window int, action TADAction, at time.Time) TADDecision {
		t.Helper()
		job := show("").Schedule.Jobs[window-1]
		decision, err := local.DecideTAD(owner, task.ID, schedule.ID, window, TADDecisionInput{Action: action, Actor: "Invoker", Revision: job.Revision, At: at})
		require(t, err)
		if !decision.Valid() {
			t.Fatalf("invalid decision receipt: %+v", decision)
		}
		return decision
	}
	rescheduled := decide(1, TADReschedule, fixtureTime.Add(8*time.Second).UTC())
	assertEqual(t, rescheduled.IntentAt, fixtureTime.Add(8*time.Second))
	now = fixtureTime.Add(11 * time.Second)
	sweep(time.Time{})
	assertEqual(t, show("").Schedule.Jobs[1].State, TADScheduled) // Ordinary tick lateness.
	sweep(fixtureTime.Add(10 * time.Second))
	current := show("").Schedule
	assertEqual(t, current.Jobs[0].State, TADMissed)
	assertEqual(t, current.Jobs[1].State, TADScheduled) // Equality is still eligible.
	if current.Jobs[0].Notice == firstNotice.ID {
		t.Fatal("second missed episode reused the first decision's notice")
	}
	paused, err := local.PauseProjectExecution(owner, 1, "Pause fixture")
	require(t, err)
	_, err = local.DecideTAD(owner, task.ID, schedule.ID, 1, TADDecisionInput{Action: TADRun, Actor: "Invoker", Revision: current.Jobs[0].Revision})
	assertError(t, err, ErrTransition)
	assertEqual(t, show("").BlockedReason, "Project execution is paused.")
	now = fixtureTime.Add(21 * time.Second)
	_, err = local.EnableProjectExecution(owner, paused.Revision, "Resume fixture")
	require(t, err)
	sweep(time.Time{})
	assertEqual(t, show("").Schedule.Jobs[1].State, TADMissed)
	assertEqual(t, show("").Schedule.Jobs[2].State, TADMissed)
	runDecision := decide(1, TADRun, time.Time{})
	assertEqual(t, runDecision.DecidedAt, now)
	assertEqual(t, runDecision.DueAt, schedule.Jobs[0].Due)
	skip := decide(2, TADSkip, time.Time{})
	assertEqual(t, skip.IntentAt, time.Time{})
	assertEqual(t, show("").Schedule.Jobs[1].State, TADSkipped)
	_, err = local.DecideTAD(owner, task.ID, schedule.ID, 1, runDecision.TADDecisionInput)
	assertError(t, err, ErrConflict)
	assertEqual(t, show("").Schedule.Jobs[0].State, TADRequested)
	paged, err := local.ListTADDecisions(owner, task.ID, schedule.ID, 1, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, paged.Items, []TADDecision{rescheduled})
	page, err := local.ListTADDecisions(owner, task.ID, schedule.ID, 1, PageRequest{Cursor: paged.NextCursor})
	require(t, err)
	assertEqual(t, page.Items, []TADDecision{runDecision})
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "Owner", PR: task.PR})
	require(t, err)
	assertEqual(t, show("").BlockedReason, "Task is stopped.")
	sweep(time.Time{})
	old := show(schedule.ID)
	assertEqual(t, old.Schedule.Jobs[0].State, TADSuperseded)
	assertEqual(t, old.Schedule.Jobs[1].State, TADSkipped)
	assertEqual(t, old.Schedule.Jobs[2].State, TADSuperseded)
	record, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, record.Phase, PhaseQA)
	raw, err = db.Get(taskDelivery, buildIndexKey(owner, task.ID))
	require(t, err)
	if len(raw) == 0 {
		t.Fatal("monitoring changed historical delivery evidence")
	}
}

func TestTADSharedDeploymentAnchorDoesNotRewriteExistingWindows(t *testing.T) {
	f := newDeliveryFixture(t)
	first, pull := f.task(t, 31)
	second, secondPull := f.task(t, 32)
	f.accept(t, fixtureDeliveryScript, nil)
	result := f.result()
	firstRun := f.launch(t, first, pull)
	require(t, f.local.FinishDelivery(firstRun, true, "", &result))
	settings := config.Config{}
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, settings))
	a, err := f.local.InspectTAD(first.ProjectID, first.ID, "")
	require(t, err)
	*f.now = f.now.Add(20 * time.Minute)
	secondRun := f.launch(t, second, secondPull)
	result.ActualAt = fixtureTime.Add(-time.Minute)
	require(t, f.local.FinishDelivery(secondRun, true, "", &result))
	require(t, f.db.Close())
	db := openFixture(t, f.path)
	local := NewLocal(db, func() time.Time { return *f.now })
	require(t, local.ReconcileTAD(t.Context(), *f.now, settings))
	old, err := local.InspectTAD(first.ProjectID, first.ID, "")
	require(t, err)
	assertEqual(t, old.Schedule, a.Schedule)
	b, err := local.InspectTAD(second.ProjectID, second.ID, "")
	require(t, err)
	assertEqual(t, b.Schedule.Anchor, result.ActualAt)
	assertEqual(t, b.Schedule.ConfirmedAt, *f.now)
	assertEqual(t, old.Schedule.ConfirmedAt, fixtureTime)
	assertEqual(t, old.Schedule.DeploymentID, b.Schedule.DeploymentID)
	if old.Schedule.ID == b.Schedule.ID || old.Schedule.Attempt == b.Schedule.Attempt {
		t.Fatal("different tasks shared a monitoring identity")
	}
	require(t, local.ReconcileTAD(t.Context(), *f.now, settings))
	rows, err := db.Scan(tadSchedules(first.ProjectID, first.ID), "", 10)
	require(t, err)
	assertEqual(t, len(rows), 1)
	_, err = local.PublishTADPlan(first.ProjectID, first.ID, first.Revision, 0,
		TADPlanInput{Actor: "Reviewer", Source: old.Source, Instructions: "Check health", Environment: "production", Capability: "Read-only"}, settings)
	require(t, err)
	newPlan, err := local.InspectTAD(first.ProjectID, first.ID, "")
	require(t, err)
	assertEqual(t, newPlan.Schedule.AnchorSource, "first_confirmed_observation")
	assertEqual(t, newPlan.Schedule.Jobs[0].Due, old.Schedule.Jobs[0].Due)
}

func TestTADReleasedArtifactAndProjectOffsets(t *testing.T) {
	local, db, artifacts, repo, commit, task := repositoryHandoffFixture(t)
	enableEligibilityProject(t, local, repo.ProjectID)
	plan := planArtifact(t, artifacts, task)
	input := releaseReviewFixture(t, local, task, commit, plan)
	released, decision, err := local.RecordHumanDecisionWithSource(repo.ProjectID, task.ID, task.Revision, input, repo)
	require(t, err)
	source, err := readTADSource(db, released)
	require(t, err)
	assertEqual(t, source, TADSource{ReleasePlan: plan, ReleaseDecision: decision.Version})
	p, err := local.PublishTADPlan(repo.ProjectID, task.ID, released.Revision, 0,
		TADPlanInput{Actor: "Reviewer", Source: source, Instructions: "Check application health.", Environment: "production", Capability: "Read-only"}, config.Config{})
	require(t, err)
	assertEqual(t, p.Source, source)
	view, err := local.InspectTAD(repo.ProjectID, task.ID, "")
	require(t, err)
	assertEqual(t, view.Plan, &p)
	amendment, err := artifacts.AppendArtifact(repo.ProjectID, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Unreleased amendment"}, strings.NewReader("new"))
	require(t, err)
	view, err = local.InspectTAD(repo.ProjectID, task.ID, "")
	require(t, err)
	assertEqual(t, view.Source, source)
	assertEqual(t, view.Plan, &p)

	withdrawn, _ := decide(t, local, released, ReturnToShaping, plan)
	view, err = local.InspectTAD(repo.ProjectID, task.ID, "")
	require(t, err)
	assertEqual(t, view.Source, TADSource{})
	withdrawn = advance(t, local, withdrawn, StartShaping, withdrawn.PR)
	withdrawn = advance(t, local, withdrawn, AwaitShapingDecision, withdrawn.PR)
	nextPlan := PlanVersion{ArtifactID: amendment.ID, Version: amendment.Version}
	next, release, err := local.RecordHumanDecisionWithSource(repo.ProjectID, task.ID, withdrawn.Revision,
		releaseReviewFixture(t, local, withdrawn, commit, nextPlan), repo)
	require(t, err)
	view, err = local.InspectTAD(repo.ProjectID, task.ID, "")
	require(t, err)
	assertEqual(t, view.Source, TADSource{ReleasePlan: nextPlan, ReleaseDecision: release.Version})
	_, err = local.PublishTADPlan(repo.ProjectID, task.ID, next.Revision, p.Version, p.TADPlanInput, config.Config{})
	assertError(t, err, ErrConflict)
}

func TestTADCorruptionAndCancellationAreHonest(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 1)
	f.accept(t, fixtureDeliveryScript, nil)
	launch := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(launch, true, "", &result))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, f.local.ReconcileTAD(ctx, time.Time{}, config.Config{}), context.Canceled)
	damageDeliveryFixture(t, f.db, taskDelivery, fmt.Sprintf("%s/%s", task.ProjectID, task.ID), []byte(`{"unknown":"field"}`))
	assertError(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}), store.ErrCorrupt)
	_, err := f.local.InspectTAD(task.ProjectID, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
	_, err = f.local.InspectTAD(task.ProjectID, task.ID, strings.Repeat("a", 32))
	assertError(t, err, ErrNotFound)
}

func TestTADHistoryRejectsUnboundDeployment(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 31)
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	require(t, f.local.ReconcileTAD(t.Context(), time.Time{}, config.Config{}))
	view, err := f.local.InspectTAD(task.ProjectID, task.ID, "")
	require(t, err)
	fake := *view.Schedule
	fake.DeploymentID = "unconfirmed-rollout"
	raw, err := json.Marshal(fake)
	require(t, err)
	damageDeliveryFixture(t, f.db, tadSchedules(task.ProjectID, task.ID), fake.ID, raw)
	_, err = f.local.InspectTAD(task.ProjectID, task.ID, "")
	assertError(t, err, store.ErrCorrupt)
}
