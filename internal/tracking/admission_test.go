package tracking

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func expectAdmission(t *testing.T, ledger *Reservations, task Task, proofs DependencyProofReader) Reservation {
	t.Helper()
	claim, selected, err := ledger.SelectAndReserve(task.ProjectID, proofs)
	require(t, err)
	if !selected || !claim.ID.Valid() {
		t.Fatalf("expected a reservation for %s, got %+v, selected %t", task.ID, claim, selected)
	}
	assertEqual(t, claim.ProjectID, task.ProjectID)
	assertEqual(t, claim.TaskID, task.ID)
	assertEqual(t, claim.TaskRevision, task.Revision)
	assertEqual(t, claim.Revision, uint64(1))
	assertEqual(t, claim.ReleasedAt, time.Time{})
	return claim
}

func expectNoAdmission(t *testing.T, ledger *Reservations, owner project.ID, proofs DependencyProofReader, want error) {
	t.Helper()
	claim, selected, err := ledger.SelectAndReserve(owner, proofs)
	if want == nil {
		require(t, err)
	} else {
		assertError(t, err, want)
	}
	assertEqual(t, selected, false)
	assertEqual(t, claim, Reservation{})
}

func TestExecutionAdmissionPriorityInstantAndIDAcrossPages(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, local, owner)
	enableReservations(t, local, other)
	older := fixtureTime.Add(-time.Minute)
	offset := older.In(time.FixedZone("east", 2*60*60))
	before := offset.Add(-time.Nanosecond)
	rows := make([]store.Change, 0, MaxPageSize+5)
	tasks := make(map[int]Task)
	for i := 1; i <= MaxPageSize+4; i++ {
		priority, at := P4, fixtureTime
		switch i {
		case 1:
			priority, at = P1, fixtureTime
		case 2:
			priority, at = P3, older
		case 3:
			priority, at = P2, older
		case MaxPageSize + 1:
			priority, at = P1, offset
		case MaxPageSize + 2:
			priority, at = P1, older
		case MaxPageSize + 3:
			priority, at = P1, before
		}
		task := Task{ID: TaskID(fmt.Sprintf("%032x", i)), ProjectID: owner, Title: "Queued fixture",
			Priority: priority, Revision: 1, Phase: PhaseBacklog, Status: StatusQueued, CreatedAt: at, UpdatedAt: at}
		tasks[i] = task
		raw, err := json.Marshal(task)
		require(t, err)
		rows = append(rows, store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: raw})
	}
	require(t, db.Write(rows, []store.NewEvent{{Namespace: "fixture"}}))
	otherTask, err := NewLocal(db, func() time.Time { return before }).CreateTask(other, NewTask{Title: "Different project", Priority: P1})
	require(t, err)
	ledger := local.Reservations(reservationSettings(t, ""))
	for _, i := range []int{MaxPageSize + 3, MaxPageSize + 1, MaxPageSize + 2, 1, 3, 2, 4} {
		task := tasks[i]
		claim := expectAdmission(t, ledger, task, nil)
		assertEqual(t, claim.ReservedAt, fixtureTime)
		indexed, err := ledger.ActiveForTask(owner, task.ID)
		require(t, err)
		assertEqual(t, indexed, claim)
		current, err := local.GetTask(owner, task.ID)
		require(t, err)
		if current.Revision != task.Revision || current.Status != task.Status || !current.CreatedAt.Equal(task.CreatedAt) {
			t.Fatalf("reservation changed task %s: %+v", task.ID, current)
		}
	}
	_, err = ledger.ActiveForTask(other, otherTask.ID)
	assertError(t, err, ErrNotFound)
	events := reservationEvents(t, db)
	assertEqual(t, len(events), 7)
	assertEqual(t, events[0].TaskID, tasks[MaxPageSize+3].ID)
}

func TestExecutionAdmissionNoSelectionAndErrorsReadNoClock(t *testing.T) {
	for _, name := range []string{"invalid owner", "invalid settings", "missing project", "implicit pause", "paused", "empty",
		"waiting", "project corruption", "control corruption", "task corruption", "bad task key", "graph corruption",
		"unselected decision corruption", "off-project active-index corruption", "adapter error", "invalid proof", "closed"} {
		t.Run(name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			cfg := reservationSettings(t, "")
			var want error
			var proof DependencyProofReader
			if name != "implicit pause" {
				enableEligibilityProject(t, local, owner)
			}
			switch name {
			case "invalid owner":
				owner, want = "invalid", ErrInvalid
			case "invalid settings":
				cfg, want = config.Config{}, ErrInvalid
			case "missing project":
				owner, want = projectID(2), ErrNotFound
			case "paused":
				_, err := local.PauseProjectExecution(owner, 1, "operator")
				require(t, err)
			case "empty":
				owner = projectID(2)
				enableReservations(t, local, owner)
			case "waiting":
				shape(t, local, task)
			case "project corruption":
				replaceEligibilityRow(t, db, projectNamespace, string(owner), []byte("{}"))
				want = store.ErrCorrupt
			case "control corruption":
				replaceEligibilityRow(t, db, executionNamespace, string(owner), []byte("{}"))
				want = store.ErrCorrupt
			case "task corruption":
				replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), []byte("{}"))
				want = store.ErrCorrupt
			case "bad task key":
				replaceEligibilityRow(t, db, taskNamespace(owner), "bad", []byte("{}"))
				want = store.ErrCorrupt
			case "graph corruption":
				replaceEligibilityRow(t, db, relationshipNamespace, string(owner), []byte("{}"))
				want = store.ErrCorrupt
			case "unselected decision corruption":
				_, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: task.Title, Priority: P1})
				require(t, err)
				other := shape(t, local, createTask(t, local, owner))
				_, release := decide(t, local, other, Release, planArtifact(t, artifacts, other))
				replaceEligibilityRow(t, db, decisionNamespace(owner, other.ID), versionKey(release.Version), nil)
				want = store.ErrCorrupt
			case "off-project active-index corruption":
				replaceEligibilityRow(t, db, reservationActiveNamespace,
					reservationActiveKey(projectID(2), task.ID), []byte("invalid"))
				want = store.ErrCorrupt
			case "adapter error", "invalid proof":
				prerequisite := createTask(t, local, owner)
				require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
				if name == "adapter error" {
					want = errSyntheticProof
					proof = func(project.ID, TaskID, func(string, string) ([]byte, error)) (DependencyProof, error) {
						return DependencyProof{}, errSyntheticProof
					}
				} else {
					want = store.ErrCorrupt
					proof = func(project.ID, TaskID, func(string, string) ([]byte, error)) (DependencyProof, error) {
						return DependencyProof{ProjectID: owner, PrerequisiteID: prerequisite.ID}, nil
					}
				}
			case "closed":
				want = store.ErrClosed
			}
			ledger := NewLocal(db, func() time.Time {
				t.Error("selection without a claim read the clock")
				return fixtureTime
			}).Reservations(cfg)
			if name == "closed" {
				require(t, db.Close())
				expectNoAdmission(t, ledger, owner, proof, want)
				return
			}
			before := inboxEvents(t, db)
			expectNoAdmission(t, ledger, owner, proof, want)
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestExecutionAdmissionChecksObservedReservationLifecycles(t *testing.T) {
	for _, name := range []string{"excess active claims", "unexplained head time", "intact", "unseen active claim", "unseen release"} {
		t.Run(name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			enableReservations(t, local, owner)
			settings := reservationSettings(t, "")
			ledger := local.Reservations(settings)
			first := takeReservation(t, ledger, createTask(t, local, owner))
			second := takeReservation(t, ledger, createTask(t, local, owner))
			var want error
			switch name {
			case "excess active claims":
				setReservationFixtureHead(t, db, 3, 1)
				want = store.ErrCorrupt
			case "unexplained head time":
				replaceReservationFixtureHeadTime(t, db, fixtureTime.Add(time.Minute))
				want = store.ErrCorrupt
			case "unseen active claim", "unseen release":
				other := projectID(2)
				enableReservations(t, local, other)
				later := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Minute) }).Reservations(settings)
				claim := takeReservation(t, later, createTask(t, local, other))
				if name == "unseen release" {
					_, err := later.Release(other, claim.ID, claim.Revision, "operator")
					require(t, err)
				}
			}
			for _, claim := range []Reservation{first, second} {
				got, err := ledger.ActiveForTask(owner, claim.TaskID)
				require(t, err)
				assertEqual(t, got, claim)
			}
			_, err := ledger.List(owner, PageRequest{})
			if want == nil {
				require(t, err)
			} else {
				assertError(t, err, want)
			}
			head, err := db.Get(fixtureHead, "global")
			require(t, err)
			before := inboxEvents(t, db)
			readOnly := NewLocal(db, func() time.Time {
				t.Fatal("selection without a claim read the clock")
				return fixtureTime
			}).Reservations(settings)
			expectNoAdmission(t, readOnly, owner, nil, want)
			assertReservationFixtureUnchanged(t, db, head, before)
		})
	}
}

func TestExecutionAdmissionChecksClaimsOnWaitingTasksAcrossPages(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	settings := reservationSettings(t, "")
	ledger := local.Reservations(settings)
	rows := make([]store.Change, 0, MaxPageSize+1)
	var endpoints []Task
	for i := 1; i <= MaxPageSize+1; i++ {
		task := Task{ID: TaskID(fmt.Sprintf("%032x", i)), ProjectID: owner, Title: "Waiting fixture",
			Priority: P4, Revision: 4, Phase: PhaseShaping, Status: StatusWaitingForUser, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
		if i == 1 || i == MaxPageSize+1 {
			task.Revision, task.Phase, task.Status = 1, PhaseBacklog, StatusQueued
			endpoints = append(endpoints, task)
		}
		raw, err := json.Marshal(task)
		require(t, err)
		rows = append(rows, store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: raw})
	}
	require(t, db.Write(rows, []store.NewEvent{{Namespace: "fixture"}}))
	for _, task := range endpoints {
		takeReservation(t, ledger, task)
		waiting := shape(t, local, task)
		snapshot, err := local.Eligibility(nil).InspectTask(owner, waiting.ID)
		require(t, err)
		assertEqual(t, snapshot.Reason, EligibilityNotQueued)
	}
	readOnly := NewLocal(db, func() time.Time {
		t.Fatal("selection without a claim read the clock")
		return fixtureTime
	}).Reservations(settings)
	expectNoAdmission(t, readOnly, owner, nil, nil)
	setReservationFixtureHead(t, db, 3, 1)
	head, err := db.Get(fixtureHead, "global")
	require(t, err)
	before := inboxEvents(t, db)
	expectNoAdmission(t, readOnly, owner, nil, store.ErrCorrupt)
	assertReservationFixtureUnchanged(t, db, head, before)
}

func TestExecutionAdmissionWorkflowPositions(t *testing.T) {
	for _, name := range []string{"Build", "unauthorized Build", "aggregate Build", "internal QA", "superseded internal QA", "external QA", "failed external QA"} {
		t.Run(name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			var err error
			pr := PRRevision{Identity: "repo#1", Revision: "a"}
			if strings.Contains(name, "external") {
				shape(t, local, task)
				task, err = local.CreateExternalReview(owner, NewTask{Title: "External review", Priority: P1}, pr)
				require(t, err)
				if name == "failed external QA" {
					task = advance(t, local, task, StartQA, pr)
					task = advance(t, local, task, ReportQAFindings, pr)
				}
			} else {
				task, err = local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: task.Title, Priority: P1})
				require(t, err)
				task = shape(t, local, task)
				plan := planArtifact(t, artifacts, task)
				task, _ = decide(t, local, task, Release, plan)
				switch name {
				case "unauthorized Build":
					task = advance(t, local, task, StartBuild, task.PR)
					task = advance(t, local, task, ReportBuildFailure, pr)
					task, _ = decide(t, local, task, Repair, plan)
					pr.Revision = "b"
					task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
					require(t, err)
				case "internal QA", "superseded internal QA":
					task = advance(t, local, task, StartBuild, task.PR)
					task = advance(t, local, task, ReportBuildReady, pr)
					if name == "superseded internal QA" {
						_, err = artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
						require(t, err)
					}
				}
			}
			child := createTask(t, local, owner)
			if name == "aggregate Build" {
				require(t, local.AttachTask(owner, child.ID, task.ID))
			}
			ledger := local.Reservations(reservationSettings(t, ""))
			switch name {
			case "Build", "internal QA", "external QA":
				claim := expectAdmission(t, ledger, task, nil)
				current, err := local.GetTask(owner, task.ID)
				require(t, err)
				assertEqual(t, current, task)
				events := reservationEvents(t, db)
				assertEqual(t, events[len(events)-1], stampedReservation{Kind: "reserved", Reservation: claim})
			default:
				expectAdmission(t, ledger, child, nil)
				_, err := ledger.ActiveForTask(owner, task.ID)
				assertError(t, err, ErrNotFound)
			}
		})
	}
}

const syntheticRevocationNamespace = "synthetic.revocations"

func proofUnlessRevoked(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
	revoked, err := get(syntheticRevocationNamespace, syntheticProofKey(owner, prerequisite))
	if revoked != nil || err != nil {
		return DependencyProof{}, err
	}
	return syntheticDependencyProof(owner, prerequisite, get)
}

func TestExecutionAdmissionDependencyProofAndDefaultUnknown(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: task.Title, Priority: P1})
	require(t, err)
	prerequisite := createTask(t, local, owner)
	require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	ledger := local.Reservations(reservationSettings(t, ""))
	prerequisiteClaim := expectAdmission(t, ledger, prerequisite, proofUnlessRevoked)
	key := syntheticProofKey(owner, prerequisite.ID)
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("confirmed-fixture"))
	expectNoAdmission(t, ledger, owner, nil, nil)
	replaceEligibilityRow(t, db, syntheticRevocationNamespace, key, []byte("revoked"))
	expectNoAdmission(t, ledger, owner, proofUnlessRevoked, nil)
	replaceEligibilityRow(t, db, syntheticRevocationNamespace, key, nil)
	claim := expectAdmission(t, ledger, task, proofUnlessRevoked)
	expectNoAdmission(t, ledger, owner, proofUnlessRevoked, nil)
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)
	reclaimed := expectAdmission(t, ledger, task, proofUnlessRevoked)
	if reclaimed.ID == claim.ID || reclaimed.ID == prerequisiteClaim.ID {
		t.Fatal("new lifecycle reused a claim identity")
	}
}

func TestExecutionAdmissionDefaultLimitAndLowerSnapshot(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, local, owner)
	enableReservations(t, local, other)
	defaults := reservationSettings(t, "")
	lower := reservationSettings(t, fmt.Sprintf(`{"version":1,"projects":{"%s":{"concurrency":1}}}`, owner))
	fallback := NewLocal(db, func() time.Time {
		t.Error("exhausted admission must not read the clock")
		return fixtureTime
	})
	ledger := local.Reservations(defaults)
	expectAdmission(t, ledger, createTask(t, local, owner), nil)
	waiting := createTask(t, local, owner)
	expectNoAdmission(t, fallback.Reservations(lower), owner, nil, ErrReservationCapacity)
	expectAdmission(t, ledger, waiting, nil)
	for range 18 {
		expectAdmission(t, ledger, createTask(t, local, owner), nil)
	}
	createTask(t, local, owner)
	before := inboxEvents(t, db)
	expectNoAdmission(t, fallback.Reservations(defaults), owner, nil, ErrReservationCapacity)
	assertEqual(t, inboxEvents(t, db), before)
	expectAdmission(t, ledger, createTask(t, local, other), nil)
}

func TestExecutionAdmissionCompetingWrappers(t *testing.T) {
	for _, scope := range []string{"same task", "project cap", "global cap", "membership ABA"} {
		t.Run(scope, func(t *testing.T) {
			local, db := backendFixture(t)
			owner, other := projectID(1), projectID(2)
			enableReservations(t, local, owner)
			enableReservations(t, local, other)
			chosen, err := local.CreateTask(owner, NewTask{Title: "First candidate", Priority: P1})
			require(t, err)
			nextOwner := owner
			document := `{"version":1,"project_concurrency":1}`
			if scope == "global cap" || scope == "membership ABA" {
				nextOwner = other
				document = `{"version":1,"global_concurrency":1}`
			}
			var second Task
			if scope != "same task" {
				second = createTask(t, local, nextOwner)
			}
			cfg := reservationSettings(t, document)
			ledger := local.Reservations(cfg)
			if scope == "membership ABA" {
				// Leave the head present with zero active claims before selection.
				seed := takeReservation(t, ledger, second)
				_, err := ledger.Release(nextOwner, seed.ID, seed.Revision, "operator")
				require(t, err)
			}
			arrived, resume := make(chan struct{}, 1), make(chan struct{})
			defer closeIfOpen(resume)
			waiting := NewLocal(db, func() time.Time {
				arrived <- struct{}{}
				<-resume
				return fixtureTime
			}).Reservations(cfg)
			type outcome struct {
				claim    Reservation
				selected bool
				err      error
			}
			result := make(chan outcome, 1)
			go func() {
				claim, selected, err := waiting.SelectAndReserve(owner, nil)
				result <- outcome{claim, selected, err}
			}()
			select {
			case <-arrived:
			case got := <-result:
				t.Fatalf("selection returned before its commit window: %+v", got)
			case <-time.After(3 * time.Second):
				t.Fatal("selection did not reach its commit window")
			}
			switch scope {
			case "same task", "project cap":
				expectAdmission(t, ledger, chosen, nil)
			case "global cap":
				expectAdmission(t, ledger, second, nil)
			case "membership ABA":
				initial := expectAdmission(t, ledger, second, nil)
				_, err := ledger.Release(nextOwner, initial.ID, initial.Revision, "operator")
				require(t, err)
			}
			before := inboxEvents(t, db)
			close(resume)
			got := <-result
			assertError(t, got.err, ErrConflict)
			assertEqual(t, got.selected, false)
			assertEqual(t, got.claim, Reservation{})
			assertEqual(t, len(arrived), 0)
			assertEqual(t, inboxEvents(t, db), before)
			switch scope {
			case "same task":
				expectNoAdmission(t, ledger, owner, nil, nil)
			case "project cap", "global cap":
				expectNoAdmission(t, ledger, owner, nil, ErrReservationCapacity)
			case "membership ABA":
				expectAdmission(t, ledger, chosen, nil)
			}
		})
	}
}

func TestExecutionAdmissionFencesSelectedEvidence(t *testing.T) {
	for _, changed := range []string{"project", "control", "task", "graph", "decision", "plan version", "plan head", "PR head", "proof", "revocation"} {
		t.Run(changed, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: task.Title, Priority: P1})
			require(t, err)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, release := decide(t, local, task, Release, plan)
			pr := PRRevision{Identity: "repo#1", Revision: "a"}
			task = advance(t, local, task, StartBuild, task.PR)
			task = advance(t, local, task, ReportBuildReady, pr)
			prerequisite := createTask(t, local, owner)
			require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
			proofKey := syntheticProofKey(owner, prerequisite.ID)
			replaceEligibilityRow(t, db, syntheticProofNamespace, proofKey, []byte("confirmed-fixture"))
			var afterMutation []store.Event
			clockReads := 0
			clock := func() time.Time {
				clockReads++
				switch changed {
				case "project":
					_, err := local.UpdateProject(owner, 1, ProjectDraft{Name: "Updated project"})
					require(t, err)
				case "control":
					_, err := local.PauseProjectExecution(owner, 1, "operator")
					require(t, err)
				case "task":
					editEligibilityTask(t, local, task)
				case "graph":
					require(t, local.RemoveDependency(owner, task.ID, prerequisite.ID))
				case "decision":
					release.Actor = "changed reviewer"
					raw, err := json.Marshal(release)
					require(t, err)
					replaceEligibilityRow(t, db, decisionNamespace(owner, task.ID), versionKey(release.Version), raw)
				case "plan version":
					ns := artifactVersionNamespace(owner, task.ID, plan.ArtifactID)
					key := versionKey(plan.Version)
					raw, err := db.Get(ns, key)
					require(t, err)
					var metadata map[string]json.RawMessage
					require(t, json.Unmarshal(raw, &metadata))
					metadata["title"] = json.RawMessage(`"Updated plan title"`)
					raw, err = json.Marshal(metadata)
					require(t, err)
					replaceEligibilityRow(t, db, ns, key, raw)
				case "plan head":
					_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
					require(t, err)
				case "PR head":
					pr.Revision = "b"
					_, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
					require(t, err)
				case "proof":
					replaceEligibilityRow(t, db, syntheticProofNamespace, proofKey, []byte("unknown-fixture"))
				case "revocation":
					replaceEligibilityRow(t, db, syntheticRevocationNamespace, proofKey, []byte("revoked"))
				}
				afterMutation = inboxEvents(t, db)
				return fixtureTime
			}
			ledger := NewLocal(db, clock).Reservations(reservationSettings(t, ""))
			expectNoAdmission(t, ledger, owner, proofUnlessRevoked, ErrConflict)
			assertEqual(t, clockReads, 1)
			assertEqual(t, inboxEvents(t, db), afterMutation)
			_, err = ledger.ActiveForTask(owner, task.ID)
			assertError(t, err, ErrNotFound)
			items, err := ledger.List(owner, PageRequest{})
			require(t, err)
			assertEqual(t, len(items.Items), 0)
		})
	}
}

func TestExecutionAdmissionChoiceReflectsReadSnapshot(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	winner, err := local.CreateTask(owner, NewTask{Title: "Winner in snapshot", Priority: P2})
	require(t, err)
	lower := createTask(t, local, owner)
	clockReads := 0
	clock := func() time.Time {
		clockReads++
		_, err := local.UpdateTask(owner, lower.ID, lower.Revision, TaskDraft{Title: lower.Title, Priority: P1})
		require(t, err)
		_, err = local.CreateTask(owner, NewTask{Title: "New top priority", Priority: P1})
		require(t, err)
		return fixtureTime
	}
	ledger := NewLocal(db, clock).Reservations(reservationSettings(t, ""))
	expectAdmission(t, ledger, winner, nil)
	assertEqual(t, clockReads, 1)
}

func TestExecutionAdmissionRetainsWinnerConditionsAcrossCandidates(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	tasks := make([]Task, 4)
	changes := make([]store.Change, 0, len(tasks))
	for i := range tasks {
		task := Task{ID: TaskID(fmt.Sprintf("%032x", i+1)), ProjectID: owner, Title: "Queued fixture",
			Priority: P2, Revision: 1, Phase: PhaseBacklog, Status: StatusQueued, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
		if i == 0 {
			task.Priority = P1
		}
		tasks[i] = task
		raw, err := json.Marshal(task)
		require(t, err)
		changes = append(changes, store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: raw})
	}
	require(t, db.Write(changes, []store.NewEvent{{Namespace: "fixture"}}))
	for i := range 2 {
		prerequisite := tasks[i+2].ID
		require(t, local.AddDependency(owner, tasks[i].ID, prerequisite))
		replaceEligibilityRow(t, db, syntheticProofNamespace, syntheticProofKey(owner, prerequisite), []byte("confirmed-fixture"))
	}
	var inspected []TaskID
	proofs := func(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
		inspected = append(inspected, prerequisite)
		return proofUnlessRevoked(owner, prerequisite, get)
	}
	clockReads := 0
	clock := func() time.Time {
		clockReads++
		assertEqual(t, inspected, []TaskID{tasks[2].ID, tasks[3].ID})
		replaceEligibilityRow(t, db, syntheticRevocationNamespace, syntheticProofKey(owner, tasks[2].ID), []byte("revoked"))
		return fixtureTime
	}
	ledger := NewLocal(db, clock).Reservations(reservationSettings(t, ""))
	expectNoAdmission(t, ledger, owner, proofs, ErrConflict)
	assertEqual(t, clockReads, 1)
	assertEqual(t, len(reservationEvents(t, db)), 0)
}
