package tracking

import (
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestInterruptedClaimRefusesDamagedAuthorityBeforeProcessCheck(t *testing.T) {
	for _, fault := range []string{"active index", "missing run", "harness receipt", "inbox subject", "generation exhausted"} {
		t.Run(fault, func(t *testing.T) {
			f := interruptedAutopilot(t, true)
			owner, id := f.task.ProjectID, f.task.ID
			switch fault {
			case "active index":
				replaceEligibilityRow(t, f.db, reservationActiveNamespace, reservationActiveKey(owner, id), []byte("invalid"))
			case "missing run":
				replaceEligibilityRow(t, f.db, runNamespace(owner), string(f.run.ID), nil)
			case "harness receipt":
				replaceEligibilityRow(t, f.db, harnessNamespace(owner), string(f.run.ID), []byte("{}"))
			case "inbox subject":
				entry, err := f.local.GetInboxEntry(owner, InboxID(f.claim.ID))
				require(t, err)
				entry.Provenance.Reference = "different"
				replaceEligibilityRow(t, f.db, inboxNamespace(owner), string(entry.ID), tadRaw(t, entry))
			case "generation exhausted":
				head, _, err := readReservationHead(f.db)
				require(t, err)
				head.Generation = ^uint64(0)
				replaceEligibilityRow(t, f.db, reservationHeadNamespace, reservationHeadKey, tadRaw(t, head))
			}
			input := releaseInput(f)
			input.ResolveInbox = true
			before := inboxEvents(t, f.db)
			checks := 0
			_, _, err := f.local.ReleaseInterruptedClaim(owner, id, f.task.Revision, input, clearCheck(t, &checks))
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, checks, 0)
			assertEqual(t, inboxEvents(t, f.db), before)
		})
	}
	local, _, _, task, claim := runFixture(t)
	prepared := bindFixtureRun(t, local, claim)
	checks := 0
	_, _, err := local.ReleaseInterruptedClaim(task.ProjectID, task.ID, task.Revision,
		ClaimReleaseInput{RunID: prepared.ID, Actor: "fixture", Note: "No launch receipt.", ResolveInbox: true}, clearCheck(t, &checks))
	assertError(t, err, ErrClaimNotHeld)
	assertEqual(t, checks, 0)
}

func TestRetiredExecutionRecoveryUsesExistingExactInterruption(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyIntendedDB)
	local := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
	rows, err := db.Scan(reservationActiveNamespace, "", 2)
	require(t, err)
	assertEqual(t, len(rows), 1)
	owner, id := parseReservationActiveKey(rows[0].Key)
	claim := ClaimID(rows[0].Value)
	runID := runIDForClaim(claim)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	entry, err := local.GetInboxEntry(owner, InboxID(claim))
	require(t, err)
	assertEqual(t, entry.TaskID, id)
	assertEqual(t, entry.Provenance.Reference, string(runID))
	entry.Provenance.Author = "Existing interruption recorder"
	replaceEligibilityRow(t, db, inboxNamespace(owner), string(entry.ID), tadRaw(t, entry))
	replaceEligibilityRow(t, db, recoveryNamespace, string(claim), nil)
	before := inboxEvents(t, db)
	require(t, local.RecoverInterruptedExecutions(t.Context()))
	assertEqual(t, inboxEvents(t, db), before)
	held, err := local.Reservations(reservationSettings(t, "")).ActiveForTask(owner, id)
	require(t, err)
	assertEqual(t, held.ID, claim)
}

func TestRetiredExecutionCannotBindOrLaunchOldWorkerClaims(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyPreparedDB)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	rows, err := db.Scan(reservationActiveNamespace, "", 2)
	require(t, err)
	assertEqual(t, len(rows), 1)
	owner, _ := parseReservationActiveKey(rows[0].Key)
	claim := ClaimID(rows[0].Value)
	runID := runIDForClaim(claim)
	run, err := local.GetRun(owner, runID)
	require(t, err)
	assertEqual(t, run.State, RunPrepared)
	assertEqual(t, run.TAD, true)

	before := inboxEvents(t, db)
	_, err = local.BindRun(owner, claim, 1)
	assertError(t, err, ErrConflict)
	expectRunIntentError(t, local, owner, runID, run.Revision, nil, ErrConflict)
	assertEqual(t, inboxEvents(t, db), before)

	replaceEligibilityRow(t, db, tadAttempts(owner), string(runID), nil)
	_, err = local.GetRun(owner, runID)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, runBindingNamespace(owner), string(claim), nil)
	replaceEligibilityRow(t, db, runNamespace(owner), string(runID), nil)
	_, err = local.BindRun(owner, claim, 1)
	assertError(t, err, store.ErrCorrupt)
	assertError(t, local.RecoverInterruptedExecutions(t.Context()), store.ErrCorrupt)
}

func TestRetiredExecutionCannotBindArchivedQAReservation(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	claim.QACorrectness = true
	task.FlowCard, task.Phase, task.Status = true, PhaseQA, StatusRunning
	replaceEligibilityRow(t, db, reservationNamespace(task.ProjectID), string(claim.ID),
		tadRaw(t, reservationRecord{Kind: "reserved", Reservation: claim}))
	replaceEligibilityRow(t, db, taskNamespace(task.ProjectID), string(task.ID), tadRaw(t, task))
	active, err := local.Reservations(reservationSettings(t, "")).ActiveForTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, active, claim)
	before := inboxEvents(t, db)
	_, err = local.BindRun(task.ProjectID, claim.ID, claim.Revision)
	assertError(t, err, ErrConflict)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestRetiredExecutionReferencesArchivedDecisionTime(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyBuildDB)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := local.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	runs, err := local.ListRuns(owner, PageRequest{})
	require(t, err)
	run := runs.Items[0]
	task, err := local.GetTask(owner, run.TaskID)
	require(t, err)
	decision, err := local.GetTaskDecision(owner, task.ID, run.DecisionVersion)
	require(t, err)
	decision.RecordedAt = task.CreatedAt.Add(-time.Second)
	replaceEligibilityRow(t, db, decisionNamespace(owner, task.ID), versionKey(decision.Version), tadRaw(t, decision))
	_, err = local.GetRun(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestRetiredExecutionRejectsChangedArchivedQAStageBinding(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyQADB)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := local.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	page, err := local.ListRuns(owner, PageRequest{})
	require(t, err)
	for _, run := range page.Items {
		if run.QASpecialized != "" {
			bad := run
			bad.Phase = "elsewhere"
			assertError(t, validateRunPurpose(db, bad), store.ErrCorrupt)
			row, err := readRunQAStage(db, run)
			require(t, err)
			row.TaskID = taskID(99)
			replaceEligibilityRow(t, db, run.QASpecialized.namespace(), string(run.ID), tadRaw(t, row))
			_, err = local.GetRun(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			continue
		}
		if run.QABaseline {
			bad := run
			bad.QABaseline = false
			assertError(t, validateRunPurpose(db, bad), store.ErrCorrupt)
			continue
		}
		if run.QACorrectness {
			bad := run
			bad.QACorrectness = false
			assertError(t, validateRunPurpose(db, bad), store.ErrCorrupt)
			row, err := readRunQAStage(db, run)
			require(t, err)
			baseline, err := readQABaseline(db, owner, row.BaselineRun)
			require(t, err)
			baseline.Report.Version++
			replaceEligibilityRow(t, db, qaBaselineNamespace, string(baseline.RunID), tadRaw(t, baseline))
			_, err = local.GetRun(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			baseline.Report.Version--
			replaceEligibilityRow(t, db, qaBaselineNamespace, string(baseline.RunID), tadRaw(t, baseline))
		}
	}
}

func TestRetiredExecutionAutopilotLaunchRechecksTrustAndDependencies(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	view := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "done", Phases: []flow.Phase{{Name: "intake",
		Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on"}}, {Name: "done"}}}}
	view, err := local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	blocked := view
	blocked.Problem = "Invalid user flow"
	assertEqual(t, blocked.AutopilotLabel("intake"), "paused")
	blocked.AcceptedDigest = "stale digest"
	_, err = local.ObserveAutopilots(t.Context(), blocked, "", 0)
	assertError(t, err, ErrConflict)
	empty := FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "done", Phases: []flow.Phase{{Name: "done"}}}}
	got, err := local.ObserveAutopilots(t.Context(), empty, "", 0)
	require(t, err)
	assertEqual(t, got, empty)
	task, err := local.CreateFlowTask(view, NewTask{Title: "Pending"})
	require(t, err)
	splitKey := splitNamespace(owner)
	replaceEligibilityRow(t, db, splitKey, string(task.ID), []byte("damaged"))
	_, _, err = local.SelectAutopilot(view, "intake")
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, splitKey, string(task.ID), nil)
	claim, _, err := local.SelectAutopilot(view, "intake")
	require(t, err)
	run := bindFixtureRun(t, local, claim)
	bundle, err := local.BeginRunResources(owner, run.ID, resourceFixtureSpec())
	require(t, err)
	bundle, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	dep, err := local.CreateFlowTask(view, NewTask{Title: "Late dependency"})
	require(t, err)
	require(t, local.AddDependency(owner, task.ID, dep.ID))
	_, _, err = local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
	require(t, local.RemoveDependency(owner, task.ID, dep.ID))
	_, err = local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	require(t, err)
	_, _, err = local.RecordHarnessLaunch(owner, run.ID, run.Revision, bundle.Revision, "codex", nil)
	assertError(t, err, ErrConflict)
	if got, err := local.GetRun(owner, run.ID); err != nil || got.State != RunPrepared {
		t.Fatalf("refused launch changed the journal: %+v %v", got, err)
	}
}
