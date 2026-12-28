package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func enableEligibilityProject(t *testing.T, local *Local, owner project.ID) {
	t.Helper()
	_, err := local.EnableProjectExecution(owner, 0, "operator")
	require(t, err)
}

func expectEligibility(t *testing.T, inspector *ExecutionEligibility, task Task, reason EligibilityReason) EligibilitySnapshot {
	t.Helper()
	snapshot, err := inspector.InspectTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, snapshot.Task, task)
	assertEqual(t, snapshot.Reason, reason)
	assertEqual(t, snapshot.Eligible(), reason == EligibilityReady)
	return snapshot
}

func replaceEligibilityRow(t *testing.T, db *store.Store, namespace, key string, value []byte) {
	t.Helper()
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: value, Delete: value == nil}},
		[]store.NewEvent{{Namespace: "fixture"}}))
}

func expectObserved(t *testing.T, db *store.Store, snapshot EligibilitySnapshot, namespace, key string) {
	t.Helper()
	want, err := db.Get(namespace, key)
	require(t, err)
	for _, condition := range snapshot.conditions {
		if condition.Namespace == namespace && condition.Key == key {
			if (condition.Expected == nil) != (want == nil) || !bytes.Equal(condition.Expected, want) {
				t.Fatalf("condition for %s/%s has %q, want %q", namespace, key, condition.Expected, want)
			}
			return
		}
	}
	t.Fatalf("missing condition for %s/%s in %+v", namespace, key, snapshot.conditions)
}

const syntheticProofNamespace = "synthetic.delivery"

func syntheticProofKey(owner project.ID, prerequisite TaskID) string {
	return string(owner) + "/" + string(prerequisite)
}

func syntheticDependencyProof(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
	value, err := get(syntheticProofNamespace, syntheticProofKey(owner, prerequisite))
	if err != nil || !bytes.Equal(value, []byte("confirmed-fixture")) {
		return DependencyProof{}, err
	}
	return DependencyProof{ProjectID: owner, PrerequisiteID: prerequisite}, nil
}

func TestExecutionEligibilityDependenciesRequireCoherentScopedEvidence(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	prerequisite := createTask(t, local, owner)
	require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	missing := expectEligibility(t, local.Eligibility(nil), task, EligibilityDependencyUnknown)
	assertEqual(t, missing.PrerequisiteID, prerequisite.ID)
	expectEligibility(t, local.Eligibility(syntheticDependencyProof), task, EligibilityDependencyUnknown)

	key := syntheticProofKey(owner, prerequisite.ID)
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("confirmed-fixture"))
	expectEligibility(t, local.Eligibility(nil), task, EligibilityDependencyUnknown)
	proveAndMutate := func(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
		proof, err := syntheticDependencyProof(owner, prerequisite, get)
		raw, getErr := get(syntheticProofNamespace, key)
		if getErr != nil {
			return DependencyProof{}, getErr
		}
		raw[0] = 'x'
		return proof, err
	}
	seen := expectEligibility(t, local.Eligibility(proveAndMutate), task, EligibilityReady)
	expectObserved(t, db, seen, syntheticProofNamespace, key)
	assertEqual(t, seen.PrerequisiteID, TaskID(""))
	require(t, db.WriteIf(seen.conditions, nil, nil))
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("unknown-fixture"))
	assertError(t, db.WriteIf(seen.conditions, nil, nil), store.ErrConflict)

	for _, tc := range []struct {
		name  string
		proof DependencyProof
		err   error
		read  bool
		want  error
	}{
		{"wrong project", DependencyProof{projectID(2), prerequisite.ID}, nil, true, store.ErrCorrupt},
		{"wrong prerequisite", DependencyProof{owner, task.ID}, nil, true, store.ErrCorrupt},
		{"no observation", DependencyProof{owner, prerequisite.ID}, nil, false, store.ErrCorrupt},
		{"adapter error", DependencyProof{}, errSyntheticProof, false, errSyntheticProof},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inspector := local.Eligibility(func(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
				if tc.read {
					if _, err := get(syntheticProofNamespace, key); err != nil {
						return DependencyProof{}, err
					}
				}
				return tc.proof, tc.err
			})
			got, err := inspector.InspectTask(owner, task.ID)
			assertError(t, err, tc.want)
			assertEqual(t, got, EligibilitySnapshot{})
		})
	}
}

var errSyntheticProof = errors.New("synthetic proof error")

func TestExecutionEligibilityIsReadOnlyAndSnapshotOwned(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	prerequisite := createTask(t, local, owner)
	require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	key := syntheticProofKey(owner, prerequisite.ID)
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("confirmed-fixture"))
	before, err := db.Events(0, 50)
	require(t, err)
	noClock := NewLocal(db, func() time.Time { t.Error("eligibility read the clock"); return time.Time{} })
	inspector := noClock.Eligibility(syntheticDependencyProof)
	first := expectEligibility(t, inspector, task, EligibilityReady)
	after, err := db.Events(0, 50)
	require(t, err)
	assertEqual(t, after, before)
	for _, location := range [][2]string{{executionNamespace, string(owner)}, {relationshipNamespace, string(owner)}, {syntheticProofNamespace, key}} {
		expectObserved(t, db, first, location[0], location[1])
	}
	for _, condition := range first.conditions {
		if len(condition.Expected) > 0 {
			condition.Expected[0] ^= 1
		}
	}
	second := expectEligibility(t, inspector, task, EligibilityReady)
	require(t, db.WriteIf(second.conditions, nil, nil))
	if err := db.WriteIf(first.conditions, nil, nil); !errors.Is(err, store.ErrConflict) {
		t.Fatal(fmt.Errorf("mutating returned observations yielded %w, want conflict", err))
	}
}

func TestExecutionEligibilityConcurrentProofReadsShareSnapshot(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	prerequisite := createTask(t, local, owner)
	require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	key := syntheticProofKey(owner, prerequisite.ID)

	// Preallocate spare bbolt pages so the concurrent writer never needs an
	// mmap resize while this read transaction is pinned.
	replaceEligibilityRow(t, db, "fixture", "padding", make([]byte, 1<<20))
	replaceEligibilityRow(t, db, "fixture", "padding", nil)
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("old-fixture"))
	replaceEligibilityRow(t, db, syntheticProofNamespace, "second", []byte("old-fixture"))

	reading := make(chan struct{})
	wrote := make(chan error, 1)
	abort := make(chan struct{})
	defer close(abort)
	go func() {
		select {
		case <-abort:
			return
		case <-reading:
		}
		_, err := local.PauseProjectExecution(owner, 1, "operator")
		if err == nil {
			err = db.Write([]store.Change{
				{Namespace: syntheticProofNamespace, Key: key, Value: []byte("new-fixture")},
				{Namespace: syntheticProofNamespace, Key: "second", Value: []byte("new-fixture")},
			}, []store.NewEvent{{Namespace: "fixture"}})
		}
		wrote <- err
	}()
	reader := func(owner project.ID, id TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
		first, err := get(syntheticProofNamespace, key)
		if err != nil {
			return DependencyProof{}, err
		}
		close(reading)
		select {
		case err := <-wrote:
			if err != nil {
				return DependencyProof{}, err
			}
		case <-time.After(5 * time.Second):
			return DependencyProof{}, errors.New("concurrent fixture writer did not finish")
		}
		second, err := get(syntheticProofNamespace, "second")
		if err != nil {
			return DependencyProof{}, err
		}
		if string(first) != "old-fixture" || string(second) != "old-fixture" {
			return DependencyProof{}, fmt.Errorf("incoherent proof: %q and %q", first, second)
		}
		return DependencyProof{owner, id}, nil
	}
	snapshot := expectEligibility(t, local.Eligibility(reader), task, EligibilityReady)
	assertError(t, db.WriteIf(snapshot.conditions, nil, nil), store.ErrConflict)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityProjectPaused)
}

func TestExecutionEligibilityProofObservationScope(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	prerequisite := createTask(t, local, owner)
	var outside func(string, string) ([]byte, error)
	provider := local.Eligibility(func(owner project.ID, id TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
		outside = get
		if _, err := get(syntheticProofNamespace, "absent"); err != nil {
			return DependencyProof{}, err
		}
		return DependencyProof{owner, id}, nil
	})
	expectEligibility(t, provider, task, EligibilityReady)
	if outside != nil {
		t.Fatal("task without prerequisites consulted proof adapter")
	}
	require(t, local.AddDependency(owner, task.ID, prerequisite.ID))
	_, err := provider.InspectTask(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
	_, err = outside(syntheticProofNamespace, "absent")
	assertError(t, err, ErrInvalid)

	key := syntheticProofKey(owner, prerequisite.ID)
	replaceEligibilityRow(t, db, syntheticProofNamespace, key, []byte("confirmed-fixture"))
	ignoreFailedObservation := local.Eligibility(func(owner project.ID, id TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
		if _, err := get(syntheticProofNamespace, ""); !errors.Is(err, store.ErrInvalid) {
			return DependencyProof{}, fmt.Errorf("invalid fixture read returned %v", err)
		}
		return syntheticDependencyProof(owner, id, get)
	})
	_, err = ignoreFailedObservation.InspectTask(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestExecutionEligibilityRejectsActiveBeforeFirstEnable(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	cfg, err := config.Load(filepath.Join(t.TempDir(), "absent.json"))
	require(t, err)
	claim, err := local.Reservations(cfg).Reserve(owner, task.ID, task.Revision)
	require(t, err)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, task, EligibilityReserved)

	ctrl, err := local.GetProjectExecution(owner)
	require(t, err)
	ctrl.UpdatedAt = claim.ReservedAt.Add(time.Nanosecond)
	raw, err := json.Marshal(ctrl)
	require(t, err)
	for _, row := range [][]byte{raw, nil} {
		replaceEligibilityRow(t, db, executionNamespace, string(owner), row)
		got, err := inspector.InspectTask(owner, task.ID)
		assertError(t, err, store.ErrCorrupt)
		assertEqual(t, got, EligibilitySnapshot{})
	}
}

func editEligibilityTask(t *testing.T, local *Local, task Task) Task {
	t.Helper()
	next, err := local.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{
		Title: task.Title, Description: "Edited task description", Priority: task.Priority,
	})
	require(t, err)
	return next
}

func TestExecutionEligibilityRejectsInvalidSnapshotRecords(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		corrupt func(*testing.T, *store.Store, Task)
		want    error
	}{
		{"project control", func(t *testing.T, db *store.Store, task Task) {
			replaceEligibilityRow(t, db, executionNamespace, string(task.ProjectID), []byte("{}"))
		}, store.ErrCorrupt},
		{"task missing", func(t *testing.T, db *store.Store, task Task) {
			replaceEligibilityRow(t, db, taskNamespace(task.ProjectID), string(task.ID), nil)
		}, ErrNotFound},
		{"relationship graph", func(t *testing.T, db *store.Store, task Task) {
			replaceEligibilityRow(t, db, relationshipNamespace, string(task.ProjectID), []byte("{}"))
		}, store.ErrCorrupt},
		{"run session", func(t *testing.T, db *store.Store, task Task) {
			replaceEligibilityRow(t, db, dispatchSessionRun, reservationActiveKey(task.ProjectID, task.ID), []byte("{}"))
		}, store.ErrCorrupt},
		{"active claim", func(t *testing.T, db *store.Store, task Task) {
			replaceEligibilityRow(t, db, reservationActiveNamespace, reservationActiveKey(task.ProjectID, task.ID), []byte("invalid"))
		}, store.ErrCorrupt},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			local, db, _, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			scenario.corrupt(t, db, task)
			before := inboxEvents(t, db)
			noClock := NewLocal(db, func() time.Time {
				t.Fatal("a rejected snapshot consulted the clock")
				return time.Time{}
			})
			snapshot, err := noClock.Eligibility(nil).InspectTask(owner, task.ID)
			assertError(t, err, scenario.want)
			assertEqual(t, snapshot, EligibilitySnapshot{})
			assertEqual(t, inboxEvents(t, db), before)
		})
	}
}

func TestExecutionEligibilityKeepsPlacementAndScopeFences(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	for _, scope := range []struct {
		owner project.ID
		task  TaskID
	}{{"invalid", task.ID}, {owner, "invalid"}} {
		got, err := inspector.InspectTask(scope.owner, scope.task)
		assertError(t, err, ErrInvalid)
		assertEqual(t, got, EligibilitySnapshot{})
	}
	replaceEligibilityRow(t, db, TodoistPlacementHoldNamespace, string(task.ID), []byte("fixture hold"))
	before := inboxEvents(t, db)
	expectEligibility(t, inspector, task, EligibilityTodoistPlacement)
	assertEqual(t, inboxEvents(t, db), before)
	replaceEligibilityRow(t, db, TodoistPlacementHoldNamespace, string(task.ID), nil)
	moved, err := local.UpdateCard(FlowView{ProjectID: owner, Definition: flow.Default()}, task.ID, task.Revision,
		CardUpdate{Actor: "fixture", Phase: PhaseBacklog, Status: StatusBlocked}, false)
	require(t, err)
	expectEligibility(t, inspector, moved.Task, EligibilityNotQueued)
}

func TestExecutionEligibilityReadsAnArchivedRunningQAClaim(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	claim := takeReservation(t, ledger, task)
	claim.QACorrectness = true
	task.FlowCard, task.Phase, task.Status = true, PhaseQA, StatusRunning
	replaceEligibilityRow(t, db, reservationNamespace(owner), string(claim.ID), fixtureJSON(t, reservationRecord{Kind: "reserved", Reservation: claim}))
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), fixtureJSON(t, task))
	before := inboxEvents(t, db)
	got, err := ledger.ActiveForTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, claim)
	assertEqual(t, inboxEvents(t, db), before)
	task.Status = StatusFailed
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), fixtureJSON(t, task))
	_, err = ledger.ActiveForTask(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
}
