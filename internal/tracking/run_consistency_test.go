package tracking

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func runReadOnly(t *testing.T, db *store.Store) *Local {
	t.Helper()
	return NewLocal(db, func() time.Time {
		t.Fatal("run operation unexpectedly consulted the clock")
		return time.Time{}
	})
}

func TestExecutionRunMissingLookupKeepsPrimaryBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-index.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	enableReservations(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, createTask(t, local, owner))
	unbound := takeReservation(t, ledger, createTask(t, local, owner))
	run := bindFixtureRun(t, local, claim)
	run, grant, err := local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
	require(t, err)
	assertEqual(t, grant, true)
	assertEqual(t, bindFixtureRun(t, runReadOnly(t, db), claim), run)

	ns := fixtureRunAudit + "." + string(owner)
	primary, err := db.Get(ns, string(run.ID))
	require(t, err)
	require(t, db.Write([]store.Change{{
		Namespace: fixtureRunAudit + ".claims." + string(owner), Key: string(claim.ID), Delete: true,
	}}, []store.NewEvent{{Namespace: "fixture"}}))
	require(t, db.Close())
	db = openFixture(t, path)
	readOnly := runReadOnly(t, db)
	before := inboxEvents(t, db)
	got, err := readOnly.RunForClaim(owner, claim.ID)
	assertError(t, err, ErrNotFound)
	assertEqual(t, got, Run{})
	got, err = readOnly.BindRun(owner, claim.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, Run{})
	expectRunIntentError(t, readOnly, owner, run.ID, 2, nil, store.ErrCorrupt)
	rows, err := db.Scan(ns, "", 3)
	require(t, err)
	assertEqual(t, rows, []store.Record{{Key: string(run.ID), Value: primary}})
	assertEqual(t, inboxEvents(t, db), before)

	local = NewLocal(db, func() time.Time { return fixtureTime })
	next := bindFixtureRun(t, local, unbound)
	if next.ID == run.ID {
		t.Fatalf("distinct claims share run ID %s", run.ID)
	}
}

func TestExecutionRunRejectsNoncanonicalPrimary(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	run := bindFixtureRun(t, local, claim)
	ns := fixtureRunAudit + "." + string(task.ProjectID)
	index := fixtureRunAudit + ".claims." + string(task.ProjectID)
	original := run.ID
	run.ID = "run_00000000000000000000000000000001"
	if original == run.ID {
		run.ID = "run_00000000000000000000000000000002"
	}
	raw, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	require(t, err)
	require(t, db.Write([]store.Change{
		{Namespace: ns, Key: string(original), Delete: true},
		{Namespace: ns, Key: string(run.ID), Value: raw},
		{Namespace: index, Key: string(claim.ID), Value: []byte(run.ID)},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	before := inboxEvents(t, db)
	readOnly := runReadOnly(t, db)
	got, err := readOnly.GetRun(task.ProjectID, run.ID)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, Run{})
	got, err = readOnly.BindRun(task.ProjectID, claim.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, Run{})
	expectRunIntentError(t, readOnly, task.ProjectID, run.ID, 1, nil, store.ErrCorrupt)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestExecutionRunFencesCanonicalPrimaryAbsence(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	owner := task.ProjectID
	var winner Run
	var afterRace []store.Event
	racing := NewLocal(db, func() time.Time {
		winner = bindFixtureRun(t, local, claim)
		require(t, db.Write([]store.Change{{
			Namespace: fixtureRunAudit + ".claims." + string(owner), Key: string(claim.ID), Delete: true,
		}}, []store.NewEvent{{Namespace: "fixture"}}))
		afterRace = inboxEvents(t, db)
		return fixtureTime
	})
	got, err := racing.BindRun(owner, claim.ID, 1)
	assertError(t, err, ErrConflict)
	assertEqual(t, got, Run{})
	assertEqual(t, inboxEvents(t, db), afterRace)
	rows, err := db.Scan(fixtureRunAudit+"."+string(owner), "", 3)
	require(t, err)
	assertEqual(t, len(rows), 1)
	assertEqual(t, rows[0].Key, string(winner.ID))
}

func TestExecutionRunPageCombinesReservationEvidence(t *testing.T) {
	for _, damage := range []string{"active count", "released count", "latest mutation", "unbound successor"} {
		t.Run(damage, func(t *testing.T) {
			local, db, ledger, task, first := runFixture(t)
			owner := task.ProjectID
			second := takeReservation(t, ledger, createTask(t, local, owner))
			want := []Run{bindFixtureRun(t, local, first), bindFixtureRun(t, local, second)}
			slices.SortFunc(want, func(a, b Run) int { return strings.Compare(string(a.ID), string(b.ID)) })
			head := reservationHead{Generation: 2, Active: 2, UpdatedAt: fixtureTime}
			switch damage {
			case "active count":
				head.Generation, head.Active = 1, 1
			case "released count":
				for _, claim := range []Reservation{first, second} {
					_, err := ledger.Release(owner, claim.ID, 1, "operator")
					require(t, err)
				}
				head.Generation, head.Active = 2, 0
			case "latest mutation":
				head.UpdatedAt = fixtureTime.Add(time.Second)
			case "unbound successor":
				_, err := ledger.Release(owner, first.ID, 1, "operator")
				require(t, err)
				takeReservation(t, ledger, task)
				head.Generation, head.Active = 3, 1
			}
			readOnly := runReadOnly(t, db)
			page, err := readOnly.ListRuns(owner, PageRequest{})
			require(t, err)
			assertEqual(t, page, Page[Run]{Items: want})
			raw, err := json.Marshal(head)
			require(t, err)
			replaceEligibilityRow(t, db, fixtureHead, "global", raw)
			before := inboxEvents(t, db)

			// Each one-run page is consistent with what that page observed.
			page, err = readOnly.ListRuns(owner, PageRequest{Limit: 1})
			require(t, err)
			assertEqual(t, page.Items, want[:1])
			if page.NextCursor == "" {
				t.Fatal("missing continuation")
			}
			page, err = readOnly.ListRuns(owner, PageRequest{Cursor: page.NextCursor})
			require(t, err)
			assertEqual(t, page, Page[Run]{Items: want[1:]})
			page, err = readOnly.ListRuns(owner, PageRequest{})
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, page, Page[Run]{})
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestExecutionRunRejectsImpossibleKnownDecisionInterval(t *testing.T) {
	for _, phase := range []Phase{PhaseBacklog, PhaseBuild} {
		t.Run(string(phase), func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			forged := PhaseShaping
			if phase == PhaseBuild {
				task = shape(t, local, task)
				plan := planArtifact(t, artifacts, task)
				task, _ = decide(t, local, task, Release, plan)
				task = advance(t, local, task, StartBuild, task.PR)
				task = advance(t, local, task, ReportBuildFailure, PRRevision{Identity: "repo#10", Revision: "head-1"})
				task, _ = decide(t, local, task, Repair, plan)
				// An alternative history at the same revision could already be in QA.
				task = editEligibilityTask(t, local, task)
				forged = PhaseQA
			}
			task = editEligibilityTask(t, local, task)
			claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
			run := bindFixtureRun(t, local, claim)
			var current Task
			if phase == PhaseBuild {
				current = advance(t, local, task, StartBuild, task.PR)
			} else {
				current = editEligibilityTask(t, local, task)
			}
			assertEqual(t, current.Revision, run.TaskRevision+1)
			assertEqual(t, current.DecisionVersion, run.DecisionVersion)
			readOnly := runReadOnly(t, db)
			assertEqual(t, bindFixtureRun(t, readOnly, claim), run)

			run.Phase, run.BuildDecisionVersion = forged, 0
			raw, err := json.Marshal(runRecord{Kind: run.State, Run: run})
			require(t, err)
			replaceEligibilityRow(t, db, fixtureRunAudit+"."+string(owner), string(run.ID), raw)
			before := inboxEvents(t, db)
			got, err := readOnly.GetRun(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, got, Run{})
			expectRunIntentError(t, readOnly, owner, run.ID, 1, nil, store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestExecutionRunReadsLegitimateLaterWorkflow(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	backlogClaim := takeReservation(t, ledger, task)
	backlogRun := bindFixtureRun(t, local, backlogClaim)
	task = shape(t, local, task)
	assertEqual(t, bindFixtureRun(t, runReadOnly(t, db), backlogClaim), backlogRun)

	_, err := ledger.Release(owner, backlogClaim.ID, 1, "operator")
	require(t, err)
	task, _ = decide(t, local, task, Release, planArtifact(t, artifacts, task))
	buildClaim := takeReservation(t, ledger, task)
	buildRun := bindFixtureRun(t, local, buildClaim)
	task = advance(t, local, task, StartBuild, task.PR)
	task = advance(t, local, task, ReportBuildReady, PRRevision{Identity: "repo#10", Revision: "head-1"})
	task = advance(t, local, task, StartQA, task.PR)
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, PRRevision{Identity: task.PR.Identity, Revision: "head-2"})
	require(t, err)
	assertEqual(t, task.DecisionVersion, buildRun.DecisionVersion)
	assertEqual(t, task.Status, StatusQueued)
	assertEqual(t, task.BuildDecisionVersion, uint64(0))
	before := inboxEvents(t, db)
	readOnly := runReadOnly(t, db)
	assertEqual(t, bindFixtureRun(t, readOnly, backlogClaim), backlogRun)
	assertEqual(t, bindFixtureRun(t, readOnly, buildClaim), buildRun)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestExecutionRunRejectsDecisionCountBeyondRevisionBudget(t *testing.T) {
	local, db, artifacts, owner, initial := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), initial)
	run := bindFixtureRun(t, local, claim)
	current := shape(t, local, initial)
	plan := planArtifact(t, artifacts, current)
	current, _ = decide(t, local, current, Release, plan)
	current = advance(t, local, current, StartBuild, current.PR)
	current = advance(t, local, current, ReportBuildFailure, PRRevision{Identity: "repo#10", Revision: "head-1"})
	current, _ = decide(t, local, current, Repair, plan)
	assertEqual(t, current.DecisionVersion, run.DecisionVersion+2)
	readOnly := runReadOnly(t, db)
	assertEqual(t, bindFixtureRun(t, readOnly, claim), run)

	// The forged Backlog subject could be reached by ordinary edits, but
	// the current task's two later decisions cannot fit into one revision.
	claim.TaskRevision, run.TaskRevision = current.Revision-1, current.Revision-1
	claimRaw, err := json.Marshal(reservationRecord{Kind: "reserved", Reservation: claim})
	require(t, err)
	runRaw, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	require(t, err)
	require(t, db.Write([]store.Change{
		{Namespace: fixtureClaims + string(owner), Key: string(claim.ID), Value: claimRaw},
		{Namespace: fixtureRunAudit + "." + string(owner), Key: string(run.ID), Value: runRaw},
	}, []store.NewEvent{{Namespace: "fixture"}}))
	before := inboxEvents(t, db)
	got, err := readOnly.GetRun(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, Run{})
	expectRunIntentError(t, readOnly, owner, run.ID, 1, nil, store.ErrCorrupt)
	assertEqual(t, inboxEvents(t, db), before)
}
