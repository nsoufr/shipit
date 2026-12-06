package tracking

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const fixtureRunAudit = "execution.runs"

func runFixture(t *testing.T) (*Local, *store.Store, *Reservations, Task, Reservation) {
	t.Helper()
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	return local, db, ledger, task, takeReservation(t, ledger, task)
}

func bindFixtureRun(t *testing.T, local *Local, claim Reservation) Run {
	t.Helper()
	run, err := local.BindRun(claim.ProjectID, claim.ID, claim.Revision)
	require(t, err)
	return run
}

func expectRunIntentError(t *testing.T, local *Local, owner project.ID, id RunID, revision uint64, proofs DependencyProofReader, want error) {
	t.Helper()
	run, grant, err := local.RecordLaunchIntent(owner, id, revision, proofs)
	assertError(t, err, want)
	assertEqual(t, grant, false)
	assertEqual(t, run, Run{})
}

func TestExecutionRunExactBindingAndCapacity(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, `{"version":1,"global_concurrency":1}`))
	claim := takeReservation(t, ledger, task)
	before := inboxEvents(t, db)
	prepared := bindFixtureRun(t, local, claim)
	if !prepared.ID.Valid() || ClaimID(prepared.ID).Valid() {
		t.Fatalf("invalid or claim-shaped run identifier %q", prepared.ID)
	}
	assertEqual(t, prepared, Run{ID: prepared.ID, ProjectID: owner, ClaimID: claim.ID,
		TaskID: task.ID, TaskRevision: task.Revision, Phase: task.Phase, Plan: task.Plan, PR: task.PR,
		State: RunPrepared, Revision: 1, CreatedAt: claim.ReservedAt})
	other := createTask(t, local, owner)
	_, err := ledger.Reserve(owner, other.ID, other.Revision)
	assertError(t, err, ErrReservationCapacity)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReserved)

	intended, grant, err := local.RecordLaunchIntent(owner, prepared.ID, prepared.Revision, nil)
	require(t, err)
	assertEqual(t, grant, true)
	want := prepared
	want.State, want.Revision, want.LaunchIntentAt = RunLaunchIntended, 2, fixtureTime
	assertEqual(t, intended, want)
	assertEqual(t, bindFixtureRun(t, local, claim), want)
	got, err := local.GetRun(owner, prepared.ID)
	require(t, err)
	assertEqual(t, got, want)
	got, err = local.RunForClaim(owner, claim.ID)
	require(t, err)
	assertEqual(t, got, want)
	still, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, still, claim)
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, task)
	_, err = ledger.Reserve(owner, other.ID, other.Revision)
	assertError(t, err, ErrReservationCapacity)

	type runEvent struct {
		Kind string `json:"kind"`
		Run
	}
	var events []runEvent
	for _, event := range inboxEvents(t, db)[len(before):] {
		if event.Namespace == fixtureRunAudit {
			var record runEvent
			require(t, json.Unmarshal(event.Data, &record))
			events = append(events, record)
		}
	}
	assertEqual(t, events, []runEvent{{"prepared", prepared}, {"launch_intended", intended}})
}

func TestExecutionRunScopedReadsAndReplay(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	owner, other := task.ProjectID, projectID(2)
	enableReservations(t, local, other)
	_, err := local.RunForClaim(owner, claim.ID)
	assertError(t, err, ErrNotFound)
	run := bindFixtureRun(t, local, claim)
	otherRun := bindFixtureRun(t, local, takeReservation(t, ledger, createTask(t, local, other)))
	next := bindFixtureRun(t, local, takeReservation(t, ledger, createTask(t, local, owner)))
	unbound := takeReservation(t, ledger, createTask(t, local, owner))
	want := []Run{run, next}
	slices.SortFunc(want, func(a, b Run) int { return strings.Compare(string(a.ID), string(b.ID)) })
	page, err := local.ListRuns(owner, PageRequest{Limit: 1})
	require(t, err)
	assertEqual(t, page.Items, want[:1])
	if page.NextCursor == "" {
		t.Fatal("expected continuation for another run in the project")
	}
	cursor := page.NextCursor
	page.Items[0].TaskID = "caller copy"
	page, err = local.ListRuns(owner, PageRequest{Cursor: cursor})
	require(t, err)
	assertEqual(t, page, Page[Run]{Items: want[1:]})
	page, err = local.ListRuns(other, PageRequest{})
	require(t, err)
	assertEqual(t, page, Page[Run]{Items: []Run{otherRun}})
	_, err = local.ListRuns(other, PageRequest{Cursor: cursor})
	assertError(t, err, ErrInvalid)
	_, err = local.ListRuns(owner, PageRequest{Limit: MaxPageSize + 1})
	assertError(t, err, ErrInvalid)
	_, err = local.ListRuns("bad", PageRequest{})
	assertError(t, err, ErrInvalid)
	_, err = local.ListRuns(projectID(3), PageRequest{})
	assertError(t, err, ErrNotFound)
	_, err = local.GetRun(owner, RunID(claim.ID))
	assertError(t, err, ErrInvalid)
	_, err = local.GetRun("bad", run.ID)
	assertError(t, err, ErrInvalid)
	_, err = local.GetRun(other, run.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.RunForClaim(other, claim.ID)
	assertError(t, err, ErrNotFound)
	_, err = local.RunForClaim("bad", claim.ID)
	assertError(t, err, ErrInvalid)
	_, err = local.RunForClaim(owner, "bad")
	assertError(t, err, ErrInvalid)
	_, err = local.BindRun(other, claim.ID, 1)
	assertError(t, err, ErrNotFound)
	_, err = local.BindRun("bad", claim.ID, 1)
	assertError(t, err, ErrInvalid)
	_, err = local.BindRun(owner, "bad", 1)
	assertError(t, err, ErrInvalid)
	_, err = local.BindRun(owner, claim.ID, 0)
	assertError(t, err, ErrInvalid)
	_, err = local.BindRun(owner, claim.ID, 2)
	assertError(t, err, ErrConflict)
	expectRunIntentError(t, local, other, run.ID, 1, nil, ErrNotFound)
	expectRunIntentError(t, local, "bad", run.ID, 1, nil, ErrInvalid)
	expectRunIntentError(t, local, owner, "bad", 1, nil, ErrInvalid)
	expectRunIntentError(t, local, owner, run.ID, 0, nil, ErrInvalid)

	_, err = ledger.Release(owner, unbound.ID, 1, "operator")
	require(t, err)
	_, err = local.BindRun(owner, unbound.ID, 1)
	assertError(t, err, ErrConflict)
	_, err = ledger.Release(owner, claim.ID, 1, "operator")
	require(t, err)
	newClaim := takeReservation(t, ledger, task)
	newRun := bindFixtureRun(t, local, newClaim)
	if newRun.ID == run.ID || newRun.ClaimID == run.ClaimID {
		t.Fatalf("successor claim reused the previous run: %+v", newRun)
	}
	_, err = local.PauseProjectExecution(owner, 1, "operator")
	require(t, err)
	editEligibilityTask(t, local, task)
	after := inboxEvents(t, db)
	readOnly := NewLocal(db, func() time.Time { t.Fatal("replay consulted the clock"); return time.Time{} })
	assertEqual(t, bindFixtureRun(t, readOnly, claim), run)
	expectRunIntentError(t, readOnly, owner, run.ID, 1, nil, ErrConflict)
	expectRunIntentError(t, readOnly, owner, newRun.ID, 1, nil, ErrConflict)
	assertEqual(t, inboxEvents(t, db), after)
}

func TestExecutionRunContentionAndReadOnlyIntentReplay(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	owner := task.ProjectID
	type result struct {
		run   Run
		grant bool
		err   error
	}
	compete := func(call func(*Local) result) Run {
		t.Helper()
		entered, proceed := make(chan struct{}, 2), make(chan struct{})
		output := make(chan result, 2)
		clock := func() time.Time {
			entered <- struct{}{}
			<-proceed
			return fixtureTime
		}
		for range 2 {
			go func() { output <- call(NewLocal(db, clock)) }()
		}
		for range 2 {
			select {
			case <-entered:
			case early := <-output:
				close(proceed)
				t.Fatalf("mutation returned before the contention fence: %+v", early)
			case <-time.After(10 * time.Second):
				close(proceed)
				t.Fatal("contending snapshots did not finish before publication")
			}
		}
		close(proceed)
		a, b := <-output, <-output
		if a.err != nil {
			a, b = b, a
		}
		require(t, a.err)
		assertEqual(t, a.grant, true)
		assertEqual(t, b.grant, false)
		assertEqual(t, b.run, Run{})
		assertError(t, b.err, ErrConflict)
		return a.run
	}
	before := len(inboxEvents(t, db))
	prepared := compete(func(local *Local) result {
		run, err := local.BindRun(owner, claim.ID, claim.Revision)
		return result{run, err == nil, err}
	})
	intended := compete(func(local *Local) result {
		run, grant, err := local.RecordLaunchIntent(owner, prepared.ID, 1, nil)
		return result{run, grant, err}
	})
	assertEqual(t, intended.Revision, uint64(2))
	assertEqual(t, len(inboxEvents(t, db)), before+2)
	_, err := local.PauseProjectExecution(owner, 1, "operator")
	require(t, err)
	beforeReplay := inboxEvents(t, db)
	proof := func(project.ID, TaskID, func(string, string) ([]byte, error)) (DependencyProof, error) {
		t.Fatal("replay consulted delivery evidence")
		return DependencyProof{}, nil
	}
	readOnly := NewLocal(db, func() time.Time { t.Fatal("replay consulted the clock"); return time.Time{} })
	expectRunIntentError(t, readOnly, owner, intended.ID, 1, proof, ErrConflict)
	expectRunIntentError(t, readOnly, owner, intended.ID, 3, proof, ErrConflict)
	got, grant, err := readOnly.RecordLaunchIntent(owner, intended.ID, 2, proof)
	require(t, err)
	assertEqual(t, got, intended)
	assertEqual(t, grant, false)
	assertEqual(t, bindFixtureRun(t, readOnly, claim), intended)
	assertEqual(t, inboxEvents(t, db), beforeReplay)
}

func TestExecutionRunValidatesCurrentExactAuthority(t *testing.T) {
	for _, scenario := range []string{"paused", "edited", "released", "replacement", "stopped", "new PR head",
		"no release for PR head", "superseded plan", "aggregate", "damaged graph", "unknown delivery", "proof error", "proof wrong scope", "proof accepted"} {
		t.Run(scenario, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			pr := PRRevision{Identity: "repo#7", Revision: "head-1"}
			if scenario == "new PR head" || scenario == "no release for PR head" {
				task = advance(t, local, task, StartBuild, task.PR)
				if scenario == "new PR head" {
					task = advance(t, local, task, ReportBuildReady, pr)
				} else {
					task = advance(t, local, task, ReportBuildFailure, pr)
					task, _ = decide(t, local, task, Repair, plan)
					pr.Revision = "head-2"
					var err error
					task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
					require(t, err)
				}
			}
			ledger := local.Reservations(reservationSettings(t, ""))
			claim := takeReservation(t, ledger, task)
			if scenario == "paused" {
				_, err := local.PauseProjectExecution(owner, 1, "operator")
				require(t, err)
			}
			run := bindFixtureRun(t, local, claim)
			assertEqual(t, run.Phase, task.Phase)
			assertEqual(t, run.Plan, task.Plan)
			assertEqual(t, run.PR, task.PR)
			assertEqual(t, run.DecisionVersion, task.DecisionVersion)
			assertEqual(t, run.BuildDecisionVersion, task.BuildDecisionVersion)
			claimAfter := claim
			want := ErrConflict
			var proofs DependencyProofReader
			switch scenario {
			case "edited":
				editEligibilityTask(t, local, task)
			case "released", "replacement":
				_, err := ledger.Release(owner, claim.ID, 1, "operator")
				require(t, err)
				claimAfter = Reservation{}
				if scenario == "replacement" {
					claimAfter = takeReservation(t, ledger, task)
				}
			case "stopped":
				decide(t, local, task, Stop, plan)
			case "new PR head":
				pr.Revision = "head-2"
				_, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
				require(t, err)
			case "superseded plan":
				_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Current"}, strings.NewReader("changed"))
				require(t, err)
			case "aggregate":
				child := createTask(t, local, owner)
				require(t, local.AttachTask(owner, child.ID, task.ID))
			case "damaged graph":
				replaceEligibilityRow(t, db, relationshipNamespace, string(owner), []byte("{}"))
				want = store.ErrCorrupt
			case "unknown delivery", "proof error", "proof wrong scope", "proof accepted":
				prerequisite := createTask(t, local, owner)
				require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
				key := syntheticProofKey(owner, prerequisite.ID)
				replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("confirmed-fixture"))
				if scenario == "proof error" {
					want = errors.New("trusted proof reader unavailable")
					proofs = func(project.ID, TaskID, func(string, string) ([]byte, error)) (DependencyProof, error) {
						return DependencyProof{}, want
					}
				} else if scenario == "proof wrong scope" {
					want = store.ErrCorrupt
					proofs = func(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
						_, err := get(syntheticProofNamespace, key)
						return DependencyProof{ProjectID: projectID(4), PrerequisiteID: prerequisite}, err
					}
				} else if scenario == "proof accepted" {
					proofs = proofUnlessRevoked
					want = nil
				}
			}
			before := inboxEvents(t, db)
			if want != nil {
				readOnly := NewLocal(db, func() time.Time { t.Fatal("ineligible launch consulted the clock"); return time.Time{} })
				expectRunIntentError(t, readOnly, owner, run.ID, 1, proofs, want)
				got, err := local.GetRun(owner, run.ID)
				require(t, err)
				assertEqual(t, got, run)
				assertEqual(t, inboxEvents(t, db), before)
			} else {
				got, grant, err := local.RecordLaunchIntent(owner, run.ID, 1, proofs)
				require(t, err)
				assertEqual(t, grant, true)
				assertEqual(t, got.State, RunLaunchIntended)
				assertEqual(t, len(inboxEvents(t, db)), len(before)+1)
			}
			active, err := ledger.ActiveForTask(owner, task.ID)
			if claimAfter.ID == "" {
				assertError(t, err, ErrNotFound)
			} else {
				require(t, err)
			}
			assertEqual(t, active, claimAfter)
		})
	}
}

func TestExecutionRunFencesCreationAndEveryLaunchObservation(t *testing.T) {
	for _, change := range []string{"bind task", "bind release", "project", "pause and resume", "task", "release and replace", "graph",
		"decision", "plan version", "plan head", "PR head", "proof", "absent revocation", "run", "claim binding"} {
		t.Run(change, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, decision := decide(t, local, task, Release, plan)
			pr := PRRevision{Identity: "repo#8", Revision: "head-1"}
			task = advance(t, local, task, StartBuild, task.PR)
			task = advance(t, local, task, ReportBuildReady, pr)
			prerequisite := createTask(t, local, owner)
			require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
			proofKey := syntheticProofKey(owner, prerequisite.ID)
			replaceEligibilityRow(t, db, syntheticProofNamespace, proofKey, []byte("confirmed-fixture"))
			ledger := local.Reservations(reservationSettings(t, ""))
			claim := takeReservation(t, ledger, task)
			isBind := strings.HasPrefix(change, "bind ")
			var run Run
			if !isBind {
				run = bindFixtureRun(t, local, claim)
			}
			var afterRace []store.Event
			clockCalls := 0
			changed := NewLocal(db, func() time.Time {
				clockCalls++
				switch change {
				case "project":
					_, err := local.UpdateProject(owner, 1, ProjectDraft{Name: "New name"})
					require(t, err)
				case "pause and resume":
					paused, err := local.PauseProjectExecution(owner, 1, "operator")
					require(t, err)
					_, err = local.EnableProjectExecution(owner, paused.Revision, "operator")
					require(t, err)
				case "bind task", "task":
					editEligibilityTask(t, local, task)
				case "bind release", "release and replace":
					_, err := ledger.Release(owner, claim.ID, 1, "operator")
					require(t, err)
					if !isBind {
						takeReservation(t, ledger, task)
					}
				case "graph":
					require(t, local.RemoveDependency(owner, task.ID, prerequisite.ID))
				case "decision":
					decision.Actor = "other record"
					raw, err := json.Marshal(decision)
					require(t, err)
					replaceEligibilityRow(t, db, decisionNamespace(owner, task.ID), versionKey(decision.Version), raw)
				case "plan version":
					ns := artifactVersionNamespace(owner, task.ID, plan.ArtifactID)
					key := versionKey(plan.Version)
					raw, err := db.Get(ns, key)
					require(t, err)
					var metadata map[string]json.RawMessage
					require(t, json.Unmarshal(raw, &metadata))
					metadata["title"] = json.RawMessage(`"Revised title"`)
					raw, err = json.Marshal(metadata)
					require(t, err)
					replaceEligibilityRow(t, db, ns, key, raw)
				case "plan head":
					_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
					require(t, err)
				case "PR head":
					pr.Revision = "head-2"
					_, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
					require(t, err)
				case "proof":
					replaceEligibilityRow(t, db, syntheticProofNamespace, proofKey, []byte("unknown-fixture"))
				case "absent revocation":
					replaceEligibilityRow(t, db, syntheticRevocationNamespace, proofKey, []byte("revoked"))
				case "run":
					got, grant, err := local.RecordLaunchIntent(owner, run.ID, 1, proofUnlessRevoked)
					require(t, err)
					assertEqual(t, grant, true)
					assertEqual(t, got.Revision, uint64(2))
				case "claim binding":
					replaceEligibilityRow(t, db, fixtureRunAudit+".claims."+string(owner), string(claim.ID), []byte("not a run ID"))
				}
				afterRace = inboxEvents(t, db)
				return fixtureTime
			})
			if isBind {
				got, err := changed.BindRun(owner, claim.ID, 1)
				assertError(t, err, ErrConflict)
				assertEqual(t, got, Run{})
				_, err = local.RunForClaim(owner, claim.ID)
				assertError(t, err, ErrNotFound)
			} else {
				expectRunIntentError(t, changed, owner, run.ID, 1, proofUnlessRevoked, ErrConflict)
			}
			assertEqual(t, clockCalls, 1)
			assertEqual(t, inboxEvents(t, db), afterRace)
		})
	}
}

func TestExecutionRunClockAndAtomicStoreFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.db")
	db := openFixture(t, path)
	var now = fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	cfg := reservationSettings(t, "")
	claim := takeReservation(t, local.Reservations(cfg), task)
	before := inboxEvents(t, db)
	for _, invalidTime := range []time.Time{{}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		invalid := NewLocal(db, func() time.Time { return invalidTime })
		got, err := invalid.BindRun(owner, claim.ID, claim.Revision)
		assertError(t, err, ErrInvalid)
		assertEqual(t, got, Run{})
	}
	stale := takeReservation(t, local.Reservations(cfg), createTask(t, local, owner))
	staleTask, err := local.GetTask(owner, stale.TaskID)
	require(t, err)
	editEligibilityTask(t, local, staleTask)
	_, err = local.BindRun(owner, stale.ID, 1)
	assertError(t, err, ErrConflict)
	_, err = local.RunForClaim(owner, claim.ID)
	assertError(t, err, ErrNotFound)
	assertEqual(t, len(inboxEvents(t, db)), len(before)+3)
	before = inboxEvents(t, db)
	closedAtBind := NewLocal(db, func() time.Time {
		require(t, db.Close())
		return fixtureTime
	})
	got, err := closedAtBind.BindRun(owner, claim.ID, 1)
	assertError(t, err, store.ErrClosed)
	assertEqual(t, got, Run{})
	_, err = closedAtBind.GetRun(owner, "run_00000000000000000000000000000001")
	assertError(t, err, store.ErrClosed)
	_, err = closedAtBind.ListRuns(owner, PageRequest{})
	assertError(t, err, store.ErrClosed)

	db = openFixture(t, path)
	local = NewLocal(db, func() time.Time { return now })
	_, err = local.RunForClaim(owner, claim.ID)
	assertError(t, err, ErrNotFound)
	assertEqual(t, inboxEvents(t, db), before)

	now = fixtureTime.Add(time.Minute)
	paused, err := local.PauseProjectExecution(owner, 1, "operator")
	require(t, err)
	now = fixtureTime.In(time.FixedZone("negative offset", -18000))
	prepared := bindFixtureRun(t, local, claim)
	assertEqual(t, prepared.CreatedAt, paused.UpdatedAt)
	now = fixtureTime.Add(2 * time.Minute)
	enabled, err := local.EnableProjectExecution(owner, 2, "operator")
	require(t, err)
	for _, invalidTime := range []time.Time{{}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		invalid := NewLocal(db, func() time.Time { return invalidTime })
		expectRunIntentError(t, invalid, owner, prepared.ID, 1, nil, ErrInvalid)
	}
	before = inboxEvents(t, db)
	closedAtIntent := NewLocal(db, func() time.Time {
		require(t, db.Close())
		return fixtureTime
	})
	expectRunIntentError(t, closedAtIntent, owner, prepared.ID, 1, nil, store.ErrClosed)

	db = openFixture(t, path)
	now = fixtureTime.Add(-time.Hour)
	local = NewLocal(db, func() time.Time { return now })
	got, err = local.GetRun(owner, prepared.ID)
	require(t, err)
	assertEqual(t, got, prepared)
	assertEqual(t, inboxEvents(t, db), before)
	got, grant, err := local.RecordLaunchIntent(owner, prepared.ID, 1, nil)
	require(t, err)
	assertEqual(t, grant, true)
	assertEqual(t, got.LaunchIntentAt, enabled.UpdatedAt)
	assertEqual(t, got.CreatedAt, prepared.CreatedAt)
}

func TestExecutionRunRejectsDamagedObservedRecords(t *testing.T) {
	for _, corruption := range []string{"bad ID", "wrong key", "foreign project", "wrong claim task", "wrong subject revision", "wrong phase",
		"bad created time", "lossy created time", "unexpected launch time", "latent intent", "intent before creation", "extra field",
		"missing index", "bad index", "dangling index", "missing claim", "missing claim identity", "missing active index", "wrong active predecessor",
		"missing control", "missing reservation head", "mismatched ledger time", "missing selected plan", "missing recorded authority", "mismatched build authority"} {
		t.Run(corruption, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			ledger := local.Reservations(reservationSettings(t, ""))
			claim := takeReservation(t, ledger, task)
			run := bindFixtureRun(t, local, claim)
			runNS, bindingNS := fixtureRunAudit+"."+string(owner), fixtureRunAudit+".claims."+string(owner)
			raw, err := db.Get(runNS, string(run.ID))
			require(t, err)
			var row map[string]any
			require(t, json.Unmarshal(raw, &row))
			change := store.Change{Namespace: runNS, Key: string(run.ID)}
			switch corruption {
			case "bad ID":
				row["id"] = string(claim.ID)
			case "wrong key":
				row["id"] = "run_00000000000000000000000000000002"
			case "foreign project":
				row["project_id"] = projectID(2)
			case "wrong claim task":
				row["task_id"] = taskID(988)
			case "wrong subject revision":
				row["task_revision"] = task.Revision + 1
			case "wrong phase":
				row["phase"] = PhaseShaping
			case "bad created time":
				row["created_at"] = "2026-01-02T03:04:05.000000006+00:00"
			case "lossy created time":
				row["created_at"] = "2026-01-02T03:04:05.0000000061Z"
			case "unexpected launch time":
				row["launch_intent_at"] = nil
			case "latent intent":
				row["kind"], row["state"], row["revision"] = RunLaunchIntended, RunLaunchIntended, 2
			case "intent before creation":
				row["kind"], row["state"], row["revision"], row["launch_intent_at"] = RunLaunchIntended, RunLaunchIntended, 2, fixtureTime.Add(-time.Second)
			case "extra field":
				row["pid"] = 123
			case "missing index":
				change = store.Change{Namespace: bindingNS, Key: string(claim.ID), Delete: true}
			case "bad index":
				change = store.Change{Namespace: bindingNS, Key: string(claim.ID), Value: []byte("not a run")}
			case "dangling index":
				change.Delete = true
			case "missing claim":
				change = store.Change{Namespace: fixtureClaims + string(owner), Key: string(claim.ID), Delete: true}
			case "missing claim identity":
				change = store.Change{Namespace: reservationIdentityNamespace, Key: string(claim.ID), Delete: true}
			case "missing active index":
				change = store.Change{Namespace: fixtureActive, Key: string(owner) + "/" + string(task.ID), Delete: true}
			case "wrong active predecessor":
				change = store.Change{Namespace: fixtureClaims + string(owner), Key: string(claim.ID)}
				claimRaw, err := db.Get(change.Namespace, change.Key)
				require(t, err)
				change.Value = []byte(strings.Replace(string(claimRaw), ".000000006Z", ".000000005Z", 1))
			case "missing control":
				change = store.Change{Namespace: executionNamespace, Key: string(owner), Delete: true}
			case "missing reservation head":
				change = store.Change{Namespace: fixtureHead, Key: "global", Delete: true}
			case "mismatched ledger time":
				head, err := db.Get(fixtureHead, "global")
				require(t, err)
				change = store.Change{Namespace: fixtureHead, Key: "global", Value: []byte(strings.Replace(string(head), ".000000006Z", ".000000007Z", 1))}
			case "missing selected plan":
				change = store.Change{Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version), Delete: true}
			case "missing recorded authority":
				change = store.Change{Namespace: decisionNamespace(owner, task.ID), Key: versionKey(task.DecisionVersion), Delete: true}
			case "mismatched build authority":
				row["build_decision_version"] = 2
			}
			if change.Namespace == runNS && !change.Delete {
				change.Value, err = json.Marshal(row)
				require(t, err)
			}
			require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			before := inboxEvents(t, db)
			want := store.ErrCorrupt
			if corruption == "dangling index" {
				want = ErrNotFound
			}
			got, err := local.GetRun(owner, run.ID)
			assertError(t, err, want)
			assertEqual(t, got, Run{})
			expectRunIntentError(t, local, owner, run.ID, 1, nil, want)
			if corruption != "dangling index" {
				_, err := local.ListRuns(owner, PageRequest{})
				assertError(t, err, store.ErrCorrupt)
			}
			if corruption != "missing index" {
				_, err := local.RunForClaim(owner, claim.ID)
				assertError(t, err, store.ErrCorrupt)
				got, err := local.BindRun(owner, claim.ID, 1)
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Run{})
			}
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestExecutionRunListsMultiplePagesAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run-pages.db")
	db := openFixture(t, path)
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner, other := projectID(1), projectID(2)
	enableReservations(t, local, owner)
	enableReservations(t, local, other)
	ledger := local.Reservations(reservationSettings(t, ""))
	otherTask := createTask(t, local, other)
	bindFixtureRun(t, local, takeReservation(t, ledger, otherTask))
	task := createTask(t, local, owner)
	var want []Run
	for range MaxPageSize + 2 {
		claim := takeReservation(t, ledger, task)
		want = append(want, bindFixtureRun(t, local, claim))
		_, err := ledger.Release(owner, claim.ID, claim.Revision, "operator")
		require(t, err)
	}
	slices.SortFunc(want, func(a, b Run) int { return strings.Compare(string(a.ID), string(b.ID)) })
	require(t, db.Close())
	db = openFixture(t, path)
	readOnly := NewLocal(db, func() time.Time { t.Fatal("list consulted the clock"); return time.Time{} })
	first, err := readOnly.ListRuns(owner, PageRequest{Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, first.Items, want[:MaxPageSize])
	if first.NextCursor == "" {
		t.Fatal("missing cursor for runs beyond a full page")
	}
	second, err := readOnly.ListRuns(owner, PageRequest{Cursor: first.NextCursor})
	require(t, err)
	assertEqual(t, second, Page[Run]{Items: want[MaxPageSize:]})
	_, err = readOnly.ListRuns(other, PageRequest{Cursor: first.NextCursor})
	assertError(t, err, ErrInvalid)
}

func TestExecutionRunHistoricalReadAfterRollbackRelease(t *testing.T) {
	local, db, ledger, task, claim := runFixture(t)
	future := fixtureTime.Add(time.Hour)
	runtime := NewLocal(db, func() time.Time { return future })
	prepared := bindFixtureRun(t, runtime, claim)
	intended, grant, err := runtime.RecordLaunchIntent(task.ProjectID, prepared.ID, 1, nil)
	require(t, err)
	assertEqual(t, grant, true)
	assertEqual(t, intended.LaunchIntentAt, future)
	released, err := ledger.Release(task.ProjectID, claim.ID, 1, "operator")
	require(t, err)
	if !released.ReleasedAt.Before(intended.CreatedAt) {
		t.Fatalf("fixture did not roll back the reservation clock: %+v %+v", released, intended)
	}
	before := inboxEvents(t, db)
	assertEqual(t, bindFixtureRun(t, local, claim), intended)
	stored, err := local.GetRun(task.ProjectID, intended.ID)
	require(t, err)
	assertEqual(t, stored, intended)
	replayed, grant, err := local.RecordLaunchIntent(task.ProjectID, intended.ID, 2, nil)
	require(t, err)
	assertEqual(t, grant, false)
	assertEqual(t, replayed, intended)
	assertEqual(t, inboxEvents(t, db), before)
}

func TestExecutionRunRejectsImpossibleHistoricalPosition(t *testing.T) {
	for _, change := range []string{"origin", "decision destination", "invalid historical position"} {
		t.Run(change, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			if change != "origin" {
				task = shape(t, local, task)
				plan := planArtifact(t, artifacts, task)
				task, _ = decide(t, local, task, Release, plan)
				task = advance(t, local, task, StartBuild, task.PR)
				task = advance(t, local, task, ReportBuildFailure, PRRevision{Identity: "repo#10", Revision: "head-1"})
				task, _ = decide(t, local, task, ReturnToShaping, plan)
				task = advance(t, local, task, StartShaping, task.PR)
				task = advance(t, local, task, AwaitShapingDecision, task.PR)
				task, _ = decide(t, local, task, Release, planArtifact(t, artifacts, task))
			}
			claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
			run := bindFixtureRun(t, local, claim)
			editEligibilityTask(t, local, task)
			got, err := local.GetRun(owner, run.ID)
			require(t, err)
			assertEqual(t, got, run)

			namespace := fixtureRunAudit + "." + string(owner)
			raw, err := db.Get(namespace, string(run.ID))
			require(t, err)
			var row map[string]any
			require(t, json.Unmarshal(raw, &row))
			row["phase"] = PhaseShaping
			if change == "decision destination" {
				row["phase"], row["build_decision_version"] = PhaseQA, 0
			}
			raw, err = json.Marshal(row)
			require(t, err)
			replaceEligibilityRow(t, db, namespace, string(run.ID), raw)
			before := inboxEvents(t, db)
			got, err = local.GetRun(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, got, Run{})
			expectRunIntentError(t, local, owner, run.ID, 1, nil, store.ErrCorrupt)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}
