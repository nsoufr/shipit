package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const fixtureDeliveryScript = "#!/bin/sh\n# reviewed fixture\n"

type deliveryFixture struct {
	local        *Local
	db           *store.Store
	path         string
	settings     config.Config
	reservations *Reservations
	now          *time.Time
	merge        string
}

func newDeliveryFixture(t *testing.T) deliveryFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delivery.db")
	db := openFixture(t, path)
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	enableEligibilityProject(t, local, owner)
	settings := reservationSettings(t, "")
	return deliveryFixture{local: local, db: db, path: path, settings: settings, reservations: local.Reservations(settings),
		now: &now, merge: strings.Repeat("e", 40)}
}

func (f deliveryFixture) accept(t *testing.T, script string, change func(*ProbeCandidate)) ProbeVersion {
	t.Helper()
	owner := projectID(1)
	run := startFixtureProbe(t, f.reservations, owner)
	candidate := fixtureProbeCandidate(script)
	if change != nil {
		change(candidate)
	}
	_, err := f.local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	_, err = f.local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeReady, "", candidate, "child-reaped-group-absent")
	require(t, err)
	view, err := f.local.ShowProbe(owner, run.ID)
	require(t, err)
	view, err = f.local.AcceptProbe(owner, run.ID, view.Token)
	require(t, err)
	return *view.Accepted
}

func (f deliveryFixture) task(t *testing.T, number int) (Task, scm.PullRequest) {
	t.Helper()
	source := PRSource{Subject: intakeSubject(number), Context: scm.PullContext{Title: "Observed contribution", Body: "Fixture scope."}}
	source.Subject.ID = int64(1000 + number)
	receipt, err := f.local.IntakeExternalReview(t.Context(), projectID(1), source)
	require(t, err)
	next := pendingPull(source.Subject)
	next.State, next.Merge.Revision = PRMerged, f.merge
	require(t, f.local.RecordPRObservation(t.Context(), receipt.Task, PRObservation{}, next, nil))
	return receipt.Task, source.Subject.Pull
}

func (f deliveryFixture) launch(t *testing.T, task Task, pull scm.PullRequest) DeliveryAttempt {
	t.Helper()
	launch, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	if !launch.Attempt.ID.Valid() || launch.Attempt.Subject.MergedRevision != f.merge {
		t.Fatalf("actual merge did not admit observation: %+v", launch)
	}
	require(t, f.local.StartDelivery(launch.Attempt))
	return launch.Attempt
}

func (f deliveryFixture) state(t *testing.T, task Task) DeliveryOutcome {
	t.Helper()
	current, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	return current.Delivery
}

func (f deliveryFixture) result() DeliveryResult {
	return DeliveryResult{State: DeliveryDeployed, DeploymentID: "deployment-45", Revision: f.merge, Evidence: []string{"verified controller rollout"}}
}

func TestDeploymentDeliveryReceiptsAndDependencies(t *testing.T) {
	f := newDeliveryFixture(t)
	first, pull := f.task(t, 17)
	second, secondPull := f.task(t, 18)
	parent, err := f.local.CreateTask(first.ProjectID, NewTask{Title: "parent", Priority: P3})
	require(t, err)
	dependent, err := f.local.CreateTask(first.ProjectID, NewTask{Title: "dependent", Priority: P1})
	require(t, err)
	require(t, f.local.AttachTask(first.ProjectID, first.ID, parent.ID))
	require(t, f.local.AttachTask(second.ProjectID, second.ID, parent.ID))
	require(t, f.local.AddDependency(first.ProjectID, dependent.ID, parent.ID))
	gate := func(want EligibilityReason) {
		t.Helper()
		eligible, err := f.local.Eligibility(ReadDeliveryProof).InspectTask(first.ProjectID, dependent.ID)
		require(t, err)
		assertEqual(t, eligible.Reason, want)
	}
	gate(EligibilityDependencyUnknown)
	without, err := f.reservations.BeginDelivery(first.ProjectID, first.ID, pull)
	require(t, err)
	assertEqual(t, without.Attempt.ID, RunID(""))
	version := f.accept(t, fixtureDeliveryScript, nil)
	firstRun := f.launch(t, first, pull)
	_, _, err = f.reservations.BeginProbe(first.ProjectID, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrReservationCapacity)
	assertEqual(t, firstRun.Version, version)
	assertEqual(t, firstRun.ScriptSHA, deliveryScriptSHA(fixtureDeliveryScript))
	result := f.result()
	require(t, f.local.FinishDelivery(firstRun, true, "", &result))
	fallback := f.state(t, first)
	assertEqual(t, fallback.TimeSource, "first_confirmed_observation")
	assertEqual(t, fallback.ActualAt, time.Time{})
	assertEqual(t, f.state(t, parent), DeliveryOutcome{})
	gate(EligibilityDependencyUnknown)

	*f.now = f.now.Add(time.Minute)
	secondRun := f.launch(t, second, secondPull)
	result.ActualAt = fixtureTime.Add(-time.Minute)
	require(t, f.local.FinishDelivery(secondRun, true, "", &result))
	firstState, secondState, parentState := f.state(t, first), f.state(t, second), f.state(t, parent)
	assertEqual(t, firstState.TimeSource, "actual_deployment")
	assertEqual(t, firstState.ObservedAt, fallback.ObservedAt)
	assertEqual(t, firstState.ActualAt, result.ActualAt)
	assertEqual(t, secondState.DeploymentID, firstState.DeploymentID)
	assertEqual(t, secondState.ObservedAt, firstState.ObservedAt)
	if firstState.Attempt == secondState.Attempt || parentState.State != DeliveryDeployed || !parentState.Aggregate || parentState.DeploymentID != "" {
		t.Fatalf("shared deployment did not preserve task/parent identity: %+v %+v %+v", firstState, secondState, parentState)
	}
	rows, err := f.db.Scan(deploymentFacts, "", 10)
	require(t, err)
	assertEqual(t, len(rows), 1)
	rows, err = f.db.Scan(taskDelivery, "", 10)
	require(t, err)
	assertEqual(t, len(rows), 2)
	gate(EligibilityReady)
	f.accept(t, "#!/bin/sh\n# newer reviewed script\n", nil)
	gate(EligibilityReady)
	fact, err := readDeployment(f.db, first.ProjectID, result.DeploymentID)
	require(t, err)
	fact.ActualAt = time.Time{}
	_, ok, err := f.reservations.SelectInvestigation(first.ProjectID, ReadDeliveryProof, func(task Task) error {
		assertEqual(t, task.ID, dependent.ID)
		raw, err := json.Marshal(fact)
		require(t, err)
		damageDeliveryFixture(t, f.db, deploymentFacts, deploymentKey(first.ProjectID, fact.ID), raw)
		return nil
	})
	assertError(t, err, ErrConflict)
	assertEqual(t, ok, false)
	claim, ok, err := f.reservations.SelectInvestigation(first.ProjectID, ReadDeliveryProof, func(task Task) error {
		assertEqual(t, task.ID, dependent.ID)
		return nil
	})
	require(t, err)
	if !ok || claim.TaskID != dependent.ID {
		t.Fatalf("genuine aggregate proof did not admit investigation: %+v", claim)
	}
	runner, err := f.local.BindRun(first.ProjectID, claim.ID, claim.Revision)
	require(t, err)
	_, _, err = f.local.RecordHumanDecision(first.ProjectID, first.ID, first.Revision, DecisionInput{Action: Stop, Actor: "Fixture", PR: first.PR})
	require(t, err)
	_, started, err := f.local.RecordLaunchIntent(first.ProjectID, runner.ID, runner.Revision, ReadDeliveryProof)
	if err == nil || started {
		t.Fatalf("stopped prerequisite passed the final barrier: %v", err)
	}
	assertEqual(t, f.state(t, parent), DeliveryOutcome{})
	current, err := f.local.GetTask(first.ProjectID, first.ID)
	require(t, err)
	if !current.Stopped || current.Delivery.State != "" {
		t.Fatalf("stop was replaced by historical receipt: %+v", current)
	}
}

func TestDeploymentDeliveryRetriesAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		stop, launch bool
	}{
		{"pending", "", true, true},
		{"unknown", "", true, true},
		{"failed", "", true, true},
		{"missing-scope", "", true, true},
		{"wrong-revision", "", true, true},
		{"prepared-restart", "", false, false},
		{"launching-restart", "", false, true},
		{"transport-failure", "nonzero-exit", true, true},
		{"uncertain-stop", "process-stop-unconfirmed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			task, pull := f.task(t, 17)
			f.accept(t, fixtureDeliveryScript, func(candidate *ProbeCandidate) {
				if tc.name == "missing-scope" {
					candidate.Services = []string{}
				}
			})
			launch, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			require(t, err)
			if tc.launch {
				require(t, f.local.StartDelivery(launch.Attempt))
			}
			result := f.result()
			switch tc.name {
			case "pending", "unknown", "failed":
				result = DeliveryResult{State: DeliveryState(tc.name)}
			case "wrong-revision":
				result.Revision = strings.Repeat("f", 40)
			}
			switch tc.name {
			case "prepared-restart", "launching-restart":
				require(t, f.db.Close())
				f.db = openFixture(t, f.path)
				f.local = NewLocal(f.db, func() time.Time { return *f.now })
				f.reservations = f.local.Reservations(f.settings)
				require(t, f.local.RecoverDelivery(t.Context()))
			case "transport-failure", "uncertain-stop":
				require(t, f.local.FinishDelivery(launch.Attempt, tc.stop, tc.reason, nil))
			default:
				require(t, f.local.FinishDelivery(launch.Attempt, tc.stop, tc.reason, &result))
			}
			if got := f.state(t, task); got.State == DeliveryDeployed {
				t.Fatalf("uncertain observation incorrectly satisfied delivery: %+v", got)
			}
			block, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			require(t, err)
			assertEqual(t, block.Attempt.ID, RunID(""))
			*f.now = f.now.Add(deliveryRetry + time.Second)
			retry, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			require(t, err)
			active := tc.name == "launching-restart" || tc.name == "uncertain-stop"
			assertEqual(t, retry.Attempt.ID == "", active)
			if active {
				require(t, f.local.RecoverDelivery(t.Context()))
				count, err := readProbeCount(f.db)
				require(t, err)
				assertEqual(t, count, uint64(1))
			}
		})
	}
}

func TestDeploymentOutputValidation(t *testing.T) {
	f := newDeliveryFixture(t)
	if validDeliveryEvidence(make([]string, 13)) {
		t.Fatal("oversized evidence list passed")
	}
	for _, bad := range []string{
		"", "null", `{"state":"pending","extra":true}`, `{"state":"unknown","state":"pending"}`,
		`{"state":"deployed"}`, `{"state":"changed"}`, `{"state":"pending","deployed_revision":"short"}`,
		`{"state":"pending","deployment_id":"\u0001"}`, `{"state":"pending","evidence":[""]}`,
		`{"state":"pending","targets":[{"service":"one","environment":"prod","state":"strange","evidence":["unverified"]}]}`,
		`{"state":"pending","targets":[{"service":"one","environment":"prod","state":"unknown","evidence":[]}]}`,
		strings.Repeat(" ", MaxDeliveryOutput+1),
	} {
		t.Run(fmt.Sprintf("%q", bad[:min(30, len(bad))]), func(t *testing.T) {
			_, err := DecodeDeliveryResult([]byte(bad))
			assertError(t, err, ErrInvalid)
		})
	}
	result := f.result()
	result.Targets = []DeliveryTarget{
		{Service: "app", Environment: "prod", State: DeliveryDeployed, Revision: f.merge, Evidence: []string{"app rollout"}},
		{Service: "db", Environment: "test", State: DeliveryDeployed, Revision: f.merge, Evidence: []string{"db rollout"}},
		{Service: "app", Environment: "test", State: "not_applicable", Evidence: []string{"no test app"}},
		{Service: "db", Environment: "prod", State: "not_applicable", Evidence: []string{"no prod db"}},
	}
	raw, err := json.Marshal(result)
	require(t, err)
	parsed, err := DecodeDeliveryResult(raw)
	require(t, err)
	if !parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("resolved target matrix did not establish complete scope")
	}
	parsed.Targets[3].Service = "app"
	if parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("duplicate target hid incomplete scope")
	}
	parsed.Targets[3].Service = "db"
	parsed.Targets[1].Revision = strings.Repeat("d", 40)
	if parsed.confirmsScope([]string{"app", "db"}, []string{"test", "prod"}) {
		t.Fatal("different deployed revision was treated as target proof")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, f.local.RecoverDelivery(ctx), context.Canceled)
}

func TestDeploymentDeliveryAuthorityAndMergeJournal(t *testing.T) {
	f := newDeliveryFixture(t)
	source := PRSource{Subject: intakeSubject(7), Context: scm.PullContext{Title: "External source"}}
	intake, err := f.local.IntakeExternalReview(t.Context(), projectID(1), source)
	require(t, err)
	task, pull := intake.Task, source.Subject.Pull
	intent := MergeReceipt{ProjectID: task.ProjectID, Pull: pull, PullID: source.Subject.ID, Head: task.PR.Revision, Scope: mergeFixtureScope, Force: true}
	authority, err := f.local.LoadMergeAuthority(task.ProjectID, pull, task.ID)
	require(t, err)
	journal, granted, err := f.local.BeginMerge(t.Context(), intent, source.Subject, nil, authority, PRMergeReceipt{}, 0, false)
	require(t, err)
	if !granted {
		t.Fatal("explicit synthetic merge not dispatched")
	}
	f.accept(t, fixtureDeliveryScript, nil)
	before, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	assertEqual(t, before.Attempt.ID, RunID(""))
	merged, err := f.local.FinishMerge(journal, f.merge, "", 200, false)
	require(t, err)
	secondRun := startFixtureProbe(t, f.reservations, task.ProjectID)
	review := finishFixtureProbe(t, f.local, secondRun, "#!/bin/sh\n# replacement\n")
	first := f.launch(t, task, pull)
	_, err = f.local.AcceptProbe(task.ProjectID, secondRun.ID, review.Token)
	require(t, err)
	ok, err := f.local.DeliveryAuthorized(first)
	require(t, err)
	assertEqual(t, ok, false)
	result := f.result()
	require(t, f.local.FinishDelivery(first, true, "", &result))
	assertEqual(t, f.state(t, task).State, DeliveryUnknown)
	assertEqual(t, f.state(t, task).Reason, "authority-changed")
	rows, err := f.db.Scan(deploymentFacts, "", 10)
	require(t, err)
	assertEqual(t, len(rows), 1)
	assertError(t, f.local.FinishDelivery(first, true, "", &result), ErrConflict)
	second := f.launch(t, task, pull)
	if second.Version.Version != 2 {
		t.Fatalf("replacement did not pin the new version: %+v", second)
	}
	result.ActualAt = fixtureTime.Add(time.Hour)
	require(t, f.local.FinishDelivery(second, true, "", &result))
	assertEqual(t, f.state(t, task).Reason, "conflicting-deployment-metadata")
	*f.now = f.now.Add(time.Minute)
	third := f.launch(t, task, pull)
	result.ActualAt = fixtureTime.Add(-time.Hour)
	require(t, f.local.FinishDelivery(third, true, "", &result))
	assertEqual(t, f.state(t, task).State, DeliveryDeployed)
	already, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	assertEqual(t, already.Attempt.ID, RunID(""))
	require(t, f.local.ReconcileMerge(merged, PRMergeReceipt{Revision: strings.Repeat("d", 40)}, 0))
	assertEqual(t, f.state(t, task).State, DeliveryState(""))
}

func TestDeploymentDeliveryDurableFaults(t *testing.T) {
	for _, tc := range []struct {
		name, phase, namespace, key string
		raw                         []byte
	}{
		{"bad task", "begin", "task", "", []byte("invalid")},
		{"bad observation", "begin", prObservationNamespace, "scope", []byte("invalid")},
		{"bad merge", "begin", "merge", "", []byte("invalid")},
		{"bad graph", "begin", relationshipNamespace, "project", []byte("invalid")},
		{"bad control", "begin", executionNamespace, "project", []byte("invalid")},
		{"bad setup head", "begin", probeHeads, "project", []byte("invalid")},
		{"missing accepted version", "begin", "version", "1", nil},
		{"bad probe count", "begin", probeActiveCount, probeCountKey, []byte("no")},
		{"bad reservation head", "begin", reservationHeadNamespace, reservationHeadKey, []byte("no")},
		{"bad latest", "begin", deliveryLatest, "scope", []byte("run_00000000000000000000000000000001")},
		{"bad receipt", "begin", taskDelivery, "scope", []byte("invalid")},
		{"bad attempt", "start", deliveryRuns, "run", []byte("invalid")},
		{"bad execution at launch", "start", executionNamespace, "project", []byte("invalid")},
		{"bad execution task", "start", "task", "", []byte("invalid")},
		{"bad execution graph", "start", relationshipNamespace, "project", []byte("invalid")},
		{"bad finish latest", "finish", deliveryActive, "project", []byte("run_00000000000000000000000000000001")},
		{"bad completion count", "finish", probeActiveCount, probeCountKey, []byte("0")},
		{"bad completion time", "finish", "", "", nil},
		{"bad completion version", "finish", "version", "accepted", nil},
		{"bad deployment record", "finish", deploymentFacts, "deployment", []byte("invalid")},
		{"bad task receipt", "finish", taskDelivery, "scope", []byte("invalid")},
		{"phantom delivery fact", "read", deploymentFacts, "deployment", nil},
		{"invalid delivered fact", "read", deploymentFacts, "deployment", []byte(`{"project_id":"bad","deployment_id":"wrong"}`)},
		{"missing delivered attempt", "read", deliveryRuns, "run", nil},
		{"wrong latest subject", "read", deliveryLatest, "scope", []byte("run_00000000000000000000000000000001")},
		{"bad projection receipt", "read", taskDelivery, "scope", []byte("invalid")},
		{"bad projection graph", "read", relationshipNamespace, "project", []byte("invalid")},
		{"bad recovery attempt", "recover", deliveryRuns, "run", []byte("invalid")},
		{"bad recovery count", "recover", probeActiveCount, probeCountKey, []byte("0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			task, pull := f.task(t, 17)
			version := f.accept(t, fixtureDeliveryScript, nil)
			result := f.result()
			var run DeliveryAttempt
			if tc.phase != "begin" {
				launch, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
				require(t, err)
				run = launch.Attempt
				if tc.phase == "finish" || tc.phase == "read" {
					require(t, f.local.StartDelivery(run))
				}
				if tc.phase == "read" {
					require(t, f.local.FinishDelivery(run, true, "", &result))
				}
			}
			ns, key := tc.namespace, tc.key
			switch ns {
			case "task":
				ns, key = taskNamespace(task.ProjectID), string(task.ID)
			case "merge":
				ns, key = mergeNamespace(task.ProjectID), mergeKey(pull)
			case "version":
				ns = probeVersions + string(task.ProjectID)
				if key == "accepted" {
					key = string(version.RunID)
				}
			}
			switch key {
			case "run":
				key = string(run.ID)
			case "scope":
				key = buildIndexKey(task.ProjectID, task.ID)
			case "project":
				key = string(task.ProjectID)
			case "deployment":
				key = deploymentKey(task.ProjectID, result.DeploymentID)
			}
			if ns == "" {
				*f.now = time.Time{}
			} else {
				damageDeliveryFixture(t, f.db, ns, key, tc.raw)
			}
			var err error
			switch tc.phase {
			case "begin":
				_, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			case "start":
				err = f.local.StartDelivery(run)
			case "finish":
				err = f.local.FinishDelivery(run, true, "", &result)
			case "read":
				_, err = ReadDeliveryProof(task.ProjectID, task.ID, f.db.Get)
			case "recover":
				err = f.local.RecoverDelivery(t.Context())
			}
			if err == nil {
				t.Fatal("invalid record permitted delivery action")
			}
		})
	}
}

func damageDeliveryFixture(t *testing.T, db *store.Store, namespace, key string, raw []byte) {
	t.Helper()
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: raw, Delete: raw == nil}}, []store.NewEvent{{Namespace: "fixture.delivery"}}))
}

func TestDeploymentDeliveryConflictingProviderEvidence(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	prior, err := f.local.GetPRObservation(task.ProjectID, task.ID)
	require(t, err)
	commit := strings.Repeat("b", 40)
	subject := intakeSubject(17)
	subject.ID = prior.PullID
	authority, err := f.local.LoadMergeAuthority(task.ProjectID, pull, task.ID)
	require(t, err)
	intent := MergeReceipt{ProjectID: task.ProjectID, Pull: pull, PullID: prior.PullID, Head: task.PR.Revision, Scope: mergeFixtureScope}
	saved, _, err := f.local.BeginMerge(t.Context(), intent, subject, nil, authority, PRMergeReceipt{Revision: commit}, 0, true)
	require(t, err)
	assertEqual(t, saved.Observation.Revision, commit)
	f.accept(t, fixtureDeliveryScript, nil)
	no, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	assertEqual(t, no.Attempt.ID, RunID(""))
	pull.Number++
	no, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	assertEqual(t, no.Attempt.ID, RunID(""))
}

func TestDeploymentDeliveryLateParentAndInboxDeduplication(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	f.accept(t, fixtureDeliveryScript, nil)
	for range 2 {
		run := f.launch(t, task, pull)
		require(t, f.local.FinishDelivery(run, true, "invalid-output", nil))
		*f.now = f.now.Add(deliveryRetry + time.Second)
	}
	page, err := f.local.ListInboxEntries(task.ProjectID, InboxFilter{}, PageRequest{})
	require(t, err)
	var failures int
	for _, entry := range page.Items {
		if entry.Kind == InboxIntegrationFailure {
			failures++
		}
	}
	assertEqual(t, failures, 1)
	run := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	parent := createTask(t, f.local, task.ProjectID)
	require(t, f.local.AttachTask(task.ProjectID, task.ID, parent.ID))
	assertEqual(t, f.state(t, parent), DeliveryOutcome{})
	no, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	assertEqual(t, no.Attempt.ID, RunID(""))
	assertEqual(t, f.state(t, parent).Aggregate, true)
	_, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	require(t, err)
	_, err = f.reservations.BeginDelivery("", task.ID, pull)
	assertError(t, err, ErrInvalid)
	_, err = ReadDeliveryProof(task.ProjectID, TaskID(strings.Repeat("c", 32)), f.db.Get)
	assertError(t, err, ErrNotFound)

	*f.now = f.now.Add(deliveryEnrichmentRetry)
	next := f.launch(t, task, pull)
	corrupt := result
	corrupt.State = DeliveryUnknown
	require(t, f.local.FinishDelivery(next, true, "", &corrupt))
	damageDeliveryFixture(t, f.db, deliveryRuns, string(run.ID), nil)
	_, err = ReadDeliveryProof(task.ProjectID, task.ID, f.db.Get)
	assertError(t, err, ErrNotFound)
}

func TestDeploymentDeliveryCurrentFactsAndCapacityFaults(t *testing.T) {
	for _, scenario := range []string{"index wrong subject", "bad setup head", "active missing capacity", "active claim corrupt", "bad clock", "unencodable clock", "stopped subject", "closed store", "bad current version", "bad aggregate graph", "bad aggregate task", "bad aggregate record", "bad aggregate child"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDeliveryFixture(t)
			task, pull := f.task(t, 17)
			f.accept(t, fixtureDeliveryScript, nil)
			var err error
			switch scenario {
			case "index wrong subject":
				run := f.launch(t, task, pull)
				require(t, f.local.FinishDelivery(run, true, "nonzero-exit", nil))
				damageDeliveryFixture(t, f.db, deliveryActive, string(task.ProjectID), []byte(run.ID))
				_, _, _, err = probeCapacity(f.db, task.ProjectID)
			case "bad setup head":
				damageDeliveryFixture(t, f.db, probeHeads, string(task.ProjectID), []byte("bad"))
				_, _, _, err = probeCapacity(f.db, task.ProjectID)
			case "active missing capacity":
				f.launch(t, task, pull)
				damageDeliveryFixture(t, f.db, probeActiveCount, probeCountKey, nil)
				_, _, _, err = probeCapacity(f.db, task.ProjectID)
			case "active claim corrupt":
				damageDeliveryFixture(t, f.db, reservationActiveNamespace, reservationActiveKey(task.ProjectID, task.ID), []byte("bad"))
				_, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			case "bad clock":
				*f.now = time.Time{}
				_, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
			case "unencodable clock":
				run := f.launch(t, task, pull)
				*f.now = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
				err = f.local.FinishDelivery(run, false, "interrupted-launch-ownership-unknown", nil)
			case "stopped subject":
				run := f.launch(t, task, pull)
				_, _, err = f.local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "Fixture", PR: task.PR})
				require(t, err)
				ok, err := f.local.DeliveryAuthorized(run)
				require(t, err)
				assertEqual(t, ok, false)
				return
			case "closed store":
				require(t, f.db.Close())
				err = f.local.RecoverDelivery(t.Context())
			case "bad current version":
				damageDeliveryFixture(t, f.db, probeVersions+string(task.ProjectID), "1", []byte("bad"))
				_, _, err = currentDeliveryProbe(f.db, task.ProjectID)
			default:
				parent := createTask(t, f.local, task.ProjectID)
				require(t, f.local.AttachTask(task.ProjectID, task.ID, parent.ID))
				run := f.launch(t, task, pull)
				reads := 0
				faulty := deliveryGetter(func(namespace, key string) ([]byte, error) {
					switch {
					case scenario == "bad aggregate graph" && namespace == relationshipNamespace:
						return nil, store.ErrCorrupt
					case scenario == "bad aggregate record" && namespace == aggregateDelivery:
						return nil, store.ErrCorrupt
					case scenario == "bad aggregate task" && namespace == taskNamespace(task.ProjectID) && key == string(parent.ID),
						scenario == "bad aggregate child" && namespace == taskNamespace(task.ProjectID) && key == string(task.ID):
						reads++
						if reads == 2 {
							return nil, store.ErrCorrupt
						}
					}
					return f.db.Get(namespace, key)
				})
				_, _, err = aggregateAncestors(faulty, run.Subject, *f.now, nil, nil)
			}
			if err == nil {
				t.Fatal("corrupt or unavailable delivery data passed")
			}
		})
	}
}

func TestDeploymentDeliveryRejectsCorruptMergedHead(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	observed, err := f.local.GetPRObservation(task.ProjectID, task.ID)
	require(t, err)
	observed.MergedHead = strings.Repeat("f", 40)
	raw, err := json.Marshal(observed)
	require(t, err)
	damageDeliveryFixture(t, f.db, prObservationNamespace, buildIndexKey(task.ProjectID, task.ID), raw)
	_, err = f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
	assertError(t, err, store.ErrCorrupt)
}
