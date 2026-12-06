package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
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

func TestExecutionEligibilityProjectAndPositions(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, task, EligibilityProjectPaused)
	enableEligibilityProject(t, local, owner)
	expectEligibility(t, inspector, task, EligibilityReady)

	task = advance(t, local, task, QueueShaping, task.PR)
	expectEligibility(t, inspector, task, EligibilityReady)
	task = advance(t, local, task, StartShaping, task.PR)
	expectEligibility(t, inspector, task, EligibilityNotQueued)
	task = advance(t, local, task, AwaitShapingDecision, task.PR)
	expectEligibility(t, inspector, task, EligibilityNotQueued)

	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	snapshot := expectEligibility(t, inspector, task, EligibilityReady)
	expectObserved(t, db, snapshot, decisionNamespace(owner, task.ID), versionKey(release.Version))
	expectObserved(t, db, snapshot, historyNamespace("artifacts", owner, task.ID), string(plan.ArtifactID))
	expectObserved(t, db, snapshot, artifactVersionNamespace(owner, task.ID, plan.ArtifactID), versionKey(plan.Version))
	task = advance(t, local, task, StartBuild, task.PR)
	expectEligibility(t, inspector, task, EligibilityNotQueued)
	pr := PRRevision{Identity: "repo#1", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildFailure, pr)
	expectEligibility(t, inspector, task, EligibilityNotQueued)
	task, _ = decide(t, local, task, Repair, plan)
	expectEligibility(t, inspector, task, EligibilityReady)
	task = advance(t, local, task, StartBuild, task.PR)
	task = advance(t, local, task, ReportBuildReady, pr)
	expectEligibility(t, inspector, task, EligibilityReady)
	task = advance(t, local, task, StartQA, pr)
	expectEligibility(t, inspector, task, EligibilityNotQueued)
	task = advance(t, local, task, ReportQAIncomplete, pr)
	expectEligibility(t, inspector, task, EligibilityNotQueued)
	task, _ = decide(t, local, task, RetryQA, plan)
	expectEligibility(t, inspector, task, EligibilityReady)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAPass, pr)
	expectEligibility(t, inspector, task, EligibilityUnsupportedPhase)
	task, _ = decide(t, local, task, Stop, plan)
	expectEligibility(t, inspector, task, EligibilityTaskStopped)

	other := createTask(t, local, owner)
	_, err := local.PauseProjectExecution(owner, 1, "operator")
	require(t, err)
	expectEligibility(t, inspector, other, EligibilityProjectPaused)
	_, err = local.EnableProjectExecution(owner, 2, "operator")
	require(t, err)
	expectEligibility(t, inspector, other, EligibilityReady)
}

func TestExecutionEligibilityLegacyTaskAndRequestedScope(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	raw, err := json.Marshal(task)
	require(t, err)
	var row map[string]json.RawMessage
	require(t, json.Unmarshal(raw, &row))
	delete(row, "phase")
	delete(row, "status")
	legacy, err := json.Marshal(row)
	require(t, err)
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), legacy)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, task, EligibilityReady)
	otherOwner := projectID(2)
	otherTask := createTask(t, local, owner)
	for _, tc := range []struct {
		owner project.ID
		task  TaskID
		want  error
	}{
		{"invalid", task.ID, ErrInvalid},
		{owner, "invalid", ErrInvalid},
		{otherOwner, task.ID, ErrNotFound},
	} {
		got, err := inspector.InspectTask(tc.owner, tc.task)
		assertError(t, err, tc.want)
		assertEqual(t, got, EligibilitySnapshot{})
	}
	createProject(t, local, otherOwner)
	_, err = inspector.InspectTask(otherOwner, otherTask.ID)
	assertError(t, err, ErrNotFound)
	require(t, db.Close())
	_, err = inspector.InspectTask(owner, task.ID)
	assertError(t, err, store.ErrClosed)
}

func TestExecutionEligibilityBuildAuthorityNeverRevivesOnPRABA(t *testing.T) {
	local, _, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	pr := PRRevision{Identity: "repo#8", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildFailure, pr)
	task, _ = decide(t, local, task, Repair, plan)
	expectEligibility(t, inspector, task, EligibilityReady)
	for _, head := range []string{"head-b", "head-a"} {
		var err error
		task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, PRRevision{Identity: pr.Identity, Revision: head})
		require(t, err)
		expectEligibility(t, inspector, task, EligibilityBuildUnauthorized)
	}
	task, _ = decide(t, local, task, ReturnToShaping, plan)
	expectEligibility(t, inspector, task, EligibilityReady)
	task = advance(t, local, task, StartShaping, pr)
	task = advance(t, local, task, AwaitShapingDecision, pr)
	task, _ = decide(t, local, task, Release, plan)
	expectEligibility(t, inspector, task, EligibilityReady)
}

func TestExecutionEligibilityCurrentInternalAndExternalQA(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	pr := PRRevision{Identity: "repo#3", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildReady, pr)
	pr.Revision = "head-b"
	task, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	snapshot := expectEligibility(t, inspector, task, EligibilityReady)
	expectObserved(t, db, snapshot, decisionNamespace(owner, task.ID), versionKey(release.Version))
	expectObserved(t, db, snapshot, historyNamespace("artifacts", owner, task.ID), string(plan.ArtifactID))
	_, err = artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
	require(t, err)
	expectEligibility(t, inspector, task, EligibilityPlanSuperseded)

	external, err := local.CreateExternalReview(owner, NewTask{Title: "Review contribution"}, pr)
	require(t, err)
	snapshot = expectEligibility(t, inspector, external, EligibilityReady)
	for _, condition := range snapshot.conditions {
		if strings.Contains(condition.Namespace, "artifact") || strings.Contains(condition.Namespace, "decision") {
			t.Fatalf("external review unexpectedly depends on a plan or decision: %+v", condition)
		}
	}
	external = advance(t, local, external, StartQA, pr)
	external = advance(t, local, external, ReportQAFindings, pr)
	external, retry := decide(t, local, external, RetryQA, PlanVersion{})
	pr.Revision = "head-c"
	external, err = local.UpdatePRRevision(owner, external.ID, external.Revision, pr)
	require(t, err)
	snapshot = expectEligibility(t, inspector, external, EligibilityReady)
	expectObserved(t, db, snapshot, decisionNamespace(owner, external.ID), versionKey(retry.Version))
}

func TestExecutionEligibilityAggregateAndReservation(t *testing.T) {
	local, db, artifacts, owner, parent := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	child := createTask(t, local, owner)
	require(t, local.AttachTask(owner, child.ID, parent.ID))
	expectEligibility(t, inspector, parent, EligibilityReady)
	parent = advance(t, local, parent, QueueShaping, parent.PR)
	expectEligibility(t, inspector, parent, EligibilityReady)
	parent = advance(t, local, parent, StartShaping, parent.PR)
	parent = advance(t, local, parent, AwaitShapingDecision, parent.PR)
	plan := planArtifact(t, artifacts, parent)
	parent, _ = decide(t, local, parent, Release, plan)
	expectEligibility(t, inspector, parent, EligibilityAggregate)
	parent = advance(t, local, parent, StartBuild, parent.PR)
	pr := PRRevision{Identity: "repo#4", Revision: "head-a"}
	parent = advance(t, local, parent, ReportBuildReady, pr)
	expectEligibility(t, inspector, parent, EligibilityAggregate)
	expectEligibility(t, inspector, child, EligibilityReady)

	cfg, err := config.Load(filepath.Join(t.TempDir(), "absent.json"))
	require(t, err)
	ledger := local.Reservations(cfg)
	claim, err := ledger.Reserve(owner, child.ID, child.Revision)
	require(t, err)
	expectEligibility(t, inspector, child, EligibilityReserved)
	unrelated := createTask(t, local, owner)
	expectEligibility(t, inspector, unrelated, EligibilityReady)
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)
	snapshot := expectEligibility(t, inspector, child, EligibilityReady)
	expectObserved(t, db, snapshot, projectNamespace, string(owner))
	expectObserved(t, db, snapshot, executionNamespace, string(owner))
	expectObserved(t, db, snapshot, taskNamespace(owner), string(child.ID))
	expectObserved(t, db, snapshot, relationshipNamespace, string(owner))
	expectObserved(t, db, snapshot, reservationActiveNamespace, reservationActiveKey(owner, child.ID))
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

func TestExecutionEligibilityReferencedCorruption(t *testing.T) {
	for _, damage := range []string{"project", "control", "task", "graph", "graph endpoint", "reservation head", "active index",
		"decision", "missing decision", "wrong decision subject", "plan head", "missing pinned plan", "superseded missing pinned plan"} {
		t.Run(damage, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, release := decide(t, local, task, Release, plan)
			ns, key := "", ""
			value := []byte("{}")
			switch damage {
			case "project":
				ns, key = projectNamespace, string(owner)
			case "control":
				ns, key = executionNamespace, string(owner)
			case "task":
				ns, key = taskNamespace(owner), string(task.ID)
			case "graph":
				ns, key = relationshipNamespace, string(owner)
			case "graph endpoint":
				other := createTask(t, local, owner)
				require(t, local.AttachTask(owner, other.ID, task.ID))
				ns, key, value = taskNamespace(owner), string(other.ID), nil
			case "reservation head":
				ns, key = reservationHeadNamespace, reservationHeadKey
			case "active index":
				ns, key = reservationActiveNamespace, reservationActiveKey(owner, task.ID)
			case "decision", "missing decision":
				ns, key = decisionNamespace(owner, task.ID), versionKey(release.Version)
				if damage == "missing decision" {
					value = nil
				}
			case "wrong decision subject":
				ns, key = decisionNamespace(owner, task.ID), versionKey(release.Version)
				release.Plan = planArtifact(t, artifacts, task)
				var err error
				value, err = json.Marshal(release)
				require(t, err)
			case "plan head":
				ns, key = historyNamespace("artifacts", owner, task.ID), string(plan.ArtifactID)
			case "missing pinned plan", "superseded missing pinned plan":
				if damage == "superseded missing pinned plan" {
					_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
					require(t, err)
				}
				ns, key, value = artifactVersionNamespace(owner, task.ID, plan.ArtifactID), versionKey(plan.Version), nil
			}
			replaceEligibilityRow(t, db, ns, key, value)
			snapshot, err := local.Eligibility(nil).InspectTask(owner, task.ID)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, snapshot, EligibilitySnapshot{})
		})
	}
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

func TestExecutionEligibilityPlanSupersededInBuild(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	next, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "New plan"}, strings.NewReader("Plan v2"))
	require(t, err)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, task, EligibilityPlanSuperseded)
	replaceEligibilityRow(t, db, artifactVersionNamespace(owner, task.ID, plan.ArtifactID), versionKey(next.Version), nil)
	_, err = inspector.InspectTask(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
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

func TestExecutionEligibilityRejectsInternalQAWithDifferentDecisionPlan(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	otherPlan := planArtifact(t, artifacts, task)
	task, decision := decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	pr := PRRevision{Identity: "repo#5", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildReady, pr)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, task, EligibilityReady)

	decision.Plan = otherPlan
	replaceDecisionRow(t, db, decision)
	got, err := inspector.InspectTask(owner, task.ID)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, EligibilitySnapshot{})
}
