package tracking

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

var fixtureTADCheck = TADCheck{ID: "status", Service: "service", Command: "read-status", Expected: "healthy", Defect: "regressed"}

func TestTADAdmitsExactRequestedIntentOnce(t *testing.T) {
	f := newTADFixture(t)
	f.input.Capability, f.input.Checks = "native-shell", []TADCheck{fixtureTADCheck}
	plan, err := f.publish()
	require(t, err)
	view, err := f.inspect()
	require(t, err)
	schedule := view.Schedule
	assertEqual(t, schedule.PlanVersion, plan.Version)

	settings := reservationSettings(t, "")
	ledger := f.local.Reservations(settings)
	owner, task := f.task.ProjectID, f.task.ID
	route := config.Route{Harness: config.Codex, Model: "fixture-exact"}
	_, err = ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	assertError(t, err, ErrConflict)
	_, err = ledger.BeginTAD(owner, task, schedule.ID, 3, route)
	assertError(t, err, ErrConflict)

	decision, err := f.local.DecideTAD(owner, task, schedule.ID, 1, TADDecisionInput{
		Action: TADRun, Actor: "Reviewer", Revision: schedule.Jobs[0].Revision,
	})
	require(t, err)
	attempt, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	require(t, err)
	assertEqual(t, attempt.ScheduleID, schedule.ID)
	assertEqual(t, attempt.DueAt, schedule.Jobs[0].Due)
	assertEqual(t, attempt.IntentAt, decision.IntentAt)
	assertEqual(t, attempt.Decision, decision.Version)
	assertEqual(t, attempt.Route, route)
	assertEqual(t, attempt.ObservedAt, time.Time{})
	run, err := f.local.GetRun(owner, attempt.RunID)
	require(t, err)
	assertEqual(t, run.State, RunPrepared)
	assertEqual(t, run.TaskID, task)
	_, err = ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	assertError(t, err, ErrConflict)

	*f.now = f.now.Add(time.Minute)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	require(t, f.local.VisitPendingTAD(t.Context(), func(owner project.ID, id RunID) error {
		return f.local.FinishTAD(owner, id, "Interrupted before launch.", nil)
	}))
	require(t, f.local.ReconcileTAD(t.Context(), *f.now, settings))
	view, err = f.inspect()
	require(t, err)
	assertEqual(t, view.Schedule.Jobs[0].State, TADAttempted)
	assertEqual(t, len(view.Attempts), 1)
	assertEqual(t, view.Attempts[0].RunID, run.ID)
	assertEqual(t, view.Attempts[0].ObservedAt, time.Time{})
	assertEqual(t, view.Attempts[0].Outcome, TADInconclusive)
	current, err := f.local.GetTask(owner, task)
	require(t, err)
	assertEqual(t, current.Delivery.State, DeliveryDeployed)
	assertEqual(t, current.Revision, f.task.Revision)
}

func readyTADFixture(t *testing.T, f tadFixture) (TADSchedule, config.Route) {
	t.Helper()
	f.input.Capability, f.input.Checks = TADShellCapability, []TADCheck{fixtureTADCheck}
	_, err := f.publish()
	require(t, err)
	view, err := f.inspect()
	require(t, err)
	for _, window := range []int{1, 2} {
		_, err := f.local.DecideTAD(f.task.ProjectID, f.task.ID, view.Schedule.ID, window, TADDecisionInput{
			Action: TADRun, Actor: "Reviewer", Revision: view.Schedule.Jobs[window-1].Revision,
		})
		require(t, err)
	}
	return *view.Schedule, config.Route{Harness: config.Codex, Model: "fixture-exact"}
}

func tadRunResources(t *testing.T, f tadFixture, schedule TADSchedule, attempt TADAttempt, sha string) RunResources {
	t.Helper()
	spec := resourceFixtureSpec()
	spec.CommonDir, spec.Commit, spec.Shared = attempt.Repository.CommonDir, sha, nil
	bundle, err := f.local.BeginRunResources(schedule.Subject.Owner, attempt.RunID, spec)
	require(t, err)
	bundle, err = f.local.AdvanceRunResources(schedule.Subject.Owner, attempt.RunID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	return bundle
}

func TestTADUncertainLaunchOwnsClaimAndDisallowsDuplicate(t *testing.T) {
	f := newTADFixture(t)
	schedule, route := readyTADFixture(t, f)
	owner, task := f.task.ProjectID, f.task.ID
	settings := reservationSettings(t, `{"version":1,"project_concurrency":1}`)
	ledger := f.local.Reservations(settings)
	attempt, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	require(t, err)
	bundle := tadRunResources(t, f, schedule, attempt, schedule.Subject.MergedRevision)
	run, err := f.local.GetRun(owner, attempt.RunID)
	require(t, err)
	_, err = ledger.Release(owner, run.ClaimID, 1, "unproven stop")
	assertError(t, err, ErrConflict)
	_, _, err = f.local.RecordLaunchIntent(owner, run.ID, 1, nil)
	assertError(t, err, ErrConflict)
	_, _, err = f.local.RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision, "claude", nil)
	assertError(t, err, ErrConflict)
	run, _, err = f.local.RecordHarnessLaunch(owner, run.ID, 1, bundle.Revision, "codex", nil)
	require(t, err)
	require(t, f.local.RecoverInterruptedExecutions(t.Context()))
	require(t, f.local.FinishTAD(owner, run.ID, "Process ownership is unconfirmed.", nil))
	require(t, f.local.FinishTAD(owner, run.ID, "Repeated reply does not write again.", nil))

	*f.now = f.now.Add(time.Minute)
	require(t, f.local.ReconcileTAD(t.Context(), *f.now, settings))
	got, err := f.inspect()
	require(t, err)
	assertEqual(t, got.Schedule.Jobs[0].State, TADAttempted)
	assertEqual(t, got.Attempts[0].Outcome, TADUncertain)
	assertEqual(t, got.Attempts[0].ObservedAt, time.Time{})
	assertEqual(t, got.Attempts[0].LaunchAt, run.LaunchIntentAt)
	_, err = ledger.BeginTAD(owner, task, schedule.ID, 1, route)
	assertError(t, err, ErrConflict)
	_, err = ledger.BeginTAD(owner, task, schedule.ID, 2, route)
	assertError(t, err, ErrConflict)
	active, err := ledger.ActiveForTask(owner, task)
	require(t, err)
	assertEqual(t, active.ID, run.ClaimID)
	_, _, err = f.local.FindNativeTarget(owner, task, "")
	assertError(t, err, ErrNativeBusy)
	rawRun, err := f.db.Get(runNamespace(owner), string(run.ID))
	require(t, err)
	damageDeliveryFixture(t, f.db, runNamespace(owner), string(run.ID), []byte("corrupt"))
	_, _, err = f.local.FindNativeTarget(owner, task, "")
	assertError(t, err, store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, runNamespace(owner), string(run.ID), rawRun)
	peer := createTask(t, f.local, owner)
	_, err = ledger.Reserve(owner, peer.ID, peer.Revision)
	assertError(t, err, ErrReservationCapacity)
	peerLedger := f.local.Reservations(reservationSettings(t, ""))
	_, err = peerLedger.Reserve(owner, peer.ID, peer.Revision)
	require(t, err)
}

func TestTADPauseAndNewPlanFenceNativeLaunch(t *testing.T) {
	for _, change := range []string{"paused then enabled", "new plan", "wrong checkout"} {
		t.Run(change, func(t *testing.T) {
			f := newTADFixture(t)
			schedule, route := readyTADFixture(t, f)
			owner, task := f.task.ProjectID, f.task.ID
			ledger := f.local.Reservations(reservationSettings(t, ""))
			attempt, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
			require(t, err)
			sha := schedule.Subject.MergedRevision
			if change == "wrong checkout" {
				sha = strings.Repeat("a", 40)
			}
			bundle := tadRunResources(t, f, schedule, attempt, sha)
			switch change {
			case "paused then enabled":
				control, err := f.local.GetProjectExecution(owner)
				require(t, err)
				paused, err := f.local.PauseProjectExecution(owner, control.Revision, "Reviewer")
				require(t, err)
				_, err = f.local.EnableProjectExecution(owner, paused.Revision, "Reviewer")
				require(t, err)
			case "new plan":
				_, err := f.local.PublishTADPlan(owner, task, f.task.Revision, schedule.PlanVersion, f.input, config.Config{})
				require(t, err)
			}
			_, _, err = f.local.RecordHarnessLaunch(owner, attempt.RunID, 1, bundle.Revision, "codex", nil)
			assertError(t, err, ErrConflict)
			_, err = f.local.GetHarnessExecution(owner, attempt.RunID)
			assertError(t, err, ErrNotFound)
			require(t, f.local.FinishTAD(owner, attempt.RunID, "Current authority or checkout changed.", nil))
			s, err := f.local.InspectTAD(owner, task, schedule.ID)
			require(t, err)
			assertEqual(t, s.Attempts[0].Outcome, TADInconclusive)
			assertEqual(t, s.Attempts[0].LaunchAt, time.Time{})
		})
	}
}

func TestTADChecksFileRejectsUnboundedOrAmbiguousChecks(t *testing.T) {
	ok := tadRaw(t, []TADCheck{fixtureTADCheck})
	got, err := DecodeTADChecks(ok)
	require(t, err)
	assertEqual(t, got, []TADCheck{fixtureTADCheck})
	other := fixtureTADCheck
	other.ID = "different"
	identical := fixtureTADCheck
	identical.Defect = identical.Expected
	unsafeText := fixtureTADCheck
	unsafeText.Command += "\nsecond command"
	for _, raw := range [][]byte{
		nil, []byte("null"), []byte(`[{"unknown":"field"}]`), make([]byte, MaxTADChecksFile+1),
		tadRaw(t, []TADCheck{fixtureTADCheck, fixtureTADCheck}), tadRaw(t, []TADCheck{fixtureTADCheck, other}),
		tadRaw(t, []TADCheck{identical}), tadRaw(t, []TADCheck{unsafeText}), tadRaw(t, make([]TADCheck, 9)),
	} {
		_, err := DecodeTADChecks(raw)
		assertError(t, err, ErrInvalid)
	}
}

func TestTADAdmissionRejectsCorruptAuthorityWithoutTakingCapacity(t *testing.T) {
	for _, fault := range []string{"task", "paused", "schedule", "plan head", "released source", "receipt replaced",
		"native lease", "active attempt", "repository", "capacity", "clock", "invalid input", "invalid limits"} {
		t.Run(fault, func(t *testing.T) {
			f := newTADFixture(t)
			schedule, route := readyTADFixture(t, f)
			owner, task := f.task.ProjectID, f.task.ID
			settings := reservationSettings(t, `{"version":1,"project_concurrency":1}`)
			ledger := f.local.Reservations(settings)
			ns, key := "", ""
			var raw []byte
			switch fault {
			case "task":
				ns, key, raw = taskNamespace(owner), string(task), []byte("invalid")
			case "paused":
				control, err := f.local.GetProjectExecution(owner)
				require(t, err)
				_, err = f.local.PauseProjectExecution(owner, control.Revision, "Fixture")
				require(t, err)
			case "schedule":
				ns, key, raw = tadSchedules(owner, task), schedule.ID, []byte("invalid")
			case "plan head":
				ns, key, raw = tadPlanHeads, buildIndexKey(owner, task), []byte("invalid")
			case "released source":
				ns, key, raw = artifactVersionNamespace(owner, task, f.input.Source.ReleasePlan.ArtifactID),
					versionKey(f.input.Source.ReleasePlan.Version), []byte("invalid")
			case "receipt replaced":
				// Keep the exact delivery attempt but remove the current receipt.
				// Historical schedule validation still succeeds.
				ns, key = taskDelivery, buildIndexKey(owner, task)
			case "native lease":
				ns, key, raw = nativeAudit, reservationActiveKey(owner, task), []byte("invalid")
			case "active attempt":
				ns, key, raw = tadActiveAttempts, buildIndexKey(owner, task), []byte("invalid")
			case "repository":
				ns, key = projectRepositoryNamespace, string(owner)
			case "capacity":
				peer := createTask(t, f.local, owner)
				_, err := ledger.Reserve(owner, peer.ID, peer.Revision)
				require(t, err)
			case "clock":
				*f.now = time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)
			case "invalid input":
				route.Harness = "invalid"
			case "invalid limits":
				ledger = f.local.Reservations(config.Config{})
			}
			if ns != "" {
				damageDeliveryFixture(t, f.db, ns, key, raw)
			}
			_, err := ledger.BeginTAD(owner, task, schedule.ID, 1, route)
			if err == nil {
				t.Fatal("faulted authority allocated a monitoring claim")
			}
			active, err := f.db.Get(reservationActiveNamespace, reservationActiveKey(owner, task))
			require(t, err)
			assertEqual(t, active, []byte(nil))
		})
	}
}

func TestTADOutcomeUsesExactObservedScopeAndSignature(t *testing.T) {
	f := newTADFixture(t)
	schedule, _ := readyTADFixture(t, f)
	view, err := f.inspect()
	require(t, err)
	plan := *view.Plan
	for _, scenario := range []string{"defect", "drift", "unknown signature", "historical", "corrupt defect index", "missing defect backlink"} {
		t.Run(scenario, func(t *testing.T) {
			reading := TADReading{Deployment: schedule.DeploymentID, Revision: schedule.Subject.MergedRevision, Environment: plan.Environment,
				Service: fixtureTADCheck.Service, Value: fixtureTADCheck.Defect}
			want := TADDefect
			switch scenario {
			case "drift":
				reading.Environment, want = "other", TADInconclusive
			case "unknown signature":
				reading.Value, want = "other", TADInconclusive
			case "historical":
				want = TADHistorical
			case "corrupt defect index":
				damageDeliveryFixture(t, f.db, tadDefects, tadDefectKey(schedule, plan, fixtureTADCheck), []byte("invalid"))
			case "missing defect backlink":
				damageDeliveryFixture(t, f.db, tadDefects, tadDefectKey(schedule, plan, fixtureTADCheck),
					tadRaw(t, tadDefectLink{Task: "deadbeefdeadbeefdeadbeefdeadbeef", Notice: "deadbeefdeadbeefdeadbeefdeadbeef"}))
			}
			attempt := TADAttempt{RunID: schedule.Attempt, Window: 1, FinishedAt: *f.now, ObservedAt: *f.now,
				Readings: []TADObservation{{Check: fixtureTADCheck.ID, ToolID: "tool", Reading: &reading}}}
			var batch tadBatch
			err := f.db.ReadRecords(func(v store.RecordView) error {
				return batch.evaluateTAD(v, schedule, plan, &attempt, scenario != "historical")
			})
			if strings.Contains(scenario, "index") || strings.Contains(scenario, "backlink") {
				assertError(t, err, store.ErrCorrupt)
			} else {
				require(t, err)
				assertEqual(t, attempt.Outcome, want)
			}
		})
	}
}

func TestTADStorageRecoveryRefusesCorruptWindowAndAttemptIndexes(t *testing.T) {
	for _, fault := range []string{"attempt", "schedule", "active index", "bad reason", "prepared readings", "missing run",
		"missing harness receipt", "unproven observation", "invalid resource", "missing plan after launch"} {
		t.Run(fault, func(t *testing.T) {
			f := newTADFixture(t)
			s, route := readyTADFixture(t, f)
			owner, task := f.task.ProjectID, f.task.ID
			a, err := f.local.Reservations(reservationSettings(t, "")).BeginTAD(owner, task, s.ID, 1, route)
			require(t, err)
			id := a.RunID
			var readings []TADObservation
			reason := "Fixture"
			var ns, key string
			var raw []byte
			switch fault {
			case "attempt":
				a.Outcome = "invalid"
				ns, key, raw = tadAttempts(owner), string(id), tadRaw(t, a)
			case "schedule":
				ns, key, raw = tadSchedules(owner, task), s.ID, []byte("malformed")
			case "active index":
				ns, key = tadActiveAttempts, buildIndexKey(owner, task)
			case "bad reason":
				reason = strings.Repeat("x", 513)
			case "prepared readings", "unproven observation", "missing plan after launch":
				readings = []TADObservation{{Check: fixtureTADCheck.ID, ToolID: "actual"}}
			case "missing run":
				id = "run_deadbeefdeadbeefdeadbeefdeadbeef"
			case "missing harness receipt", "invalid resource":
			}
			switch fault {
			case "missing harness receipt", "unproven observation", "missing plan after launch":
				bundle := tadRunResources(t, f, s, a, s.Subject.MergedRevision)
				_, grant, err := f.local.RecordHarnessLaunch(owner, id, 1, bundle.Revision, "codex", nil)
				require(t, err)
				switch fault {
				case "missing harness receipt":
					ns, key = harnessNamespace(owner), string(id)
				case "missing plan after launch":
					_, err := f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessStartFailed})
					require(t, err)
				}
			case "invalid resource":
				ns, key, raw = resourceNamespace(owner), string(id), []byte("malformed")
			}
			if ns != "" {
				damageDeliveryFixture(t, f.db, ns, key, raw)
			}
			events := inboxEvents(t, f.db)
			if fault == "attempt" {
				_, err := f.inspect()
				assertError(t, err, store.ErrCorrupt)
			}
			if err := f.local.FinishTAD(owner, id, reason, readings); err == nil {
				t.Fatal("invalid evidence or authority published a result")
			}
			assertEqual(t, inboxEvents(t, f.db), events)
		})
	}
}

func TestTADBoundedReadingsAndDeploymentScope(t *testing.T) {
	f := newTADFixture(t)
	_, route := readyTADFixture(t, f)
	owner := f.task.ProjectID
	view, err := f.inspect()
	require(t, err)
	plan := *view.Plan
	plan.Capability = "unsupported"
	if tadExecutionGap(plan, deliveryProof{}) == "" {
		t.Fatal("unsupported capability has executable authority")
	}
	plan.Capability = TADShellCapability
	scope := deliveryProof{services: []string{"service"}, targets: []DeliveryTarget{
		{Service: "service", Environment: "production", State: DeliveryDeployed},
	}}
	assertEqual(t, tadExecutionGap(plan, scope), "")
	scope.targets[0].State = DeliveryUnknown
	if tadExecutionGap(plan, scope) == "" {
		t.Fatal("unconfirmed service/environment granted authority")
	}
	valid := TADObservation{Check: fixtureTADCheck.ID, ToolID: "step", Reading: &TADReading{
		Value: "healthy", Deployment: "test", Environment: "production", Service: "service", Revision: strings.Repeat("a", 40)}}
	for _, readings := range [][]TADObservation{
		nil, {{Check: "other", ToolID: "step"}}, {{Check: fixtureTADCheck.ID, ToolID: "broken\n", Reason: "no result"}},
		{{Check: fixtureTADCheck.ID, Reading: valid.Reading}},
	} {
		if validateTADReadings(plan, readings) {
			t.Fatalf("invalid normalized reading accepted: %+v", readings)
		}
	}
	assertEqual(t, validateTADReadings(plan, []TADObservation{valid}), true)
	_, err = checkTADLaunch(f.db, runClaimObservation{}, Run{ProjectID: owner, ID: "run_deadbeefdeadbeefdeadbeefdeadbeef"}, RunResources{}, &harnessLaunchSpec{})
	assertError(t, err, ErrNotFound)
	attempt, err := f.local.Reservations(reservationSettings(t, "")).BeginTAD(owner, f.task.ID, view.Schedule.ID, 1, route)
	require(t, err)
	_, err = checkTADLaunch(f.db, runClaimObservation{}, Run{ProjectID: owner, ID: attempt.RunID}, RunResources{}, &harnessLaunchSpec{})
	assertError(t, err, ErrNotFound)
}

func TestTADScansPreservePeerErrorsAndCancellation(t *testing.T) {
	f := newTADFixture(t)
	s, route := readyTADFixture(t, f)
	owner, task := f.task.ProjectID, f.task.ID
	assertError(t, f.local.ClearTADCleanup(owner, s.Attempt), nil)
	_, err := f.local.InspectTADRun(owner, s.Attempt)
	assertError(t, err, ErrConflict)
	assertError(t, f.local.VisitTADReady(t.Context(), func(TADView) error { return ErrConflict }), ErrConflict)
	a, err := f.local.Reservations(reservationSettings(t, "")).BeginTAD(owner, task, s.ID, 1, route)
	require(t, err)
	assertError(t, f.local.VisitPendingTAD(t.Context(), func(project.ID, RunID) error { return ErrConflict }), ErrConflict)
	damageDeliveryFixture(t, f.db, tadActiveAttempts, buildIndexKey(owner, task), []byte("damaged"))
	assertError(t, f.local.VisitPendingTAD(t.Context(), func(project.ID, RunID) error { return nil }), store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, tadActiveAttempts, buildIndexKey(owner, task), []byte(a.RunID))
	damageDeliveryFixture(t, f.db, tadCleanup, string(a.RunID), []byte(owner))
	assertError(t, f.local.ClearTADCleanup(owner, a.RunID), ErrConflict)
	assertError(t, f.local.VisitTADCleanup(t.Context(), func(project.ID, RunID) error { return ErrConflict }), ErrConflict)
	damageDeliveryFixture(t, f.db, tadCleanup, string(a.RunID), []byte("damaged"))
	assertError(t, f.local.VisitTADCleanup(t.Context(), func(project.ID, RunID) error { return nil }), store.ErrCorrupt)
	damageDeliveryFixture(t, f.db, taskDelivery, "invalid-scope", []byte("damaged"))
	assertError(t, f.local.VisitTADReady(t.Context(), func(TADView) error { return nil }), store.ErrCorrupt)
	bad := versionKey(s.PlanVersion)
	damageDeliveryFixture(t, f.db, tadPlans(owner, task), bad, []byte("damaged"))
	assertError(t, f.local.VisitTADReady(t.Context(), func(TADView) error { return nil }), store.ErrCorrupt)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, f.local.VisitTADReady(ctx, func(TADView) error { return nil }), context.Canceled)
	assertError(t, f.local.VisitPendingTAD(ctx, func(project.ID, RunID) error { return nil }), context.Canceled)
	assertError(t, f.local.VisitTADCleanup(ctx, func(project.ID, RunID) error { return nil }), context.Canceled)
}

func TestTADViewRejectsForeignScheduleAndAttemptProof(t *testing.T) {
	f := newTADFixture(t)
	s, route := readyTADFixture(t, f)
	_, err := f.local.Reservations(reservationSettings(t, "")).BeginTAD(f.task.ProjectID, f.task.ID, s.ID, 1, route)
	require(t, err)
	view, err := f.inspect()
	require(t, err)
	assertEqual(t, view.Valid(), true)
	for _, fault := range []string{"foreign project", "foreign schedule", "missing attempt", "unexpected extra attempt"} {
		copy := view
		switch fault {
		case "foreign project":
			copy.ProjectID = ""
		case "foreign schedule":
			schedule := *view.Schedule
			schedule.Subject.Task = "deadbeefdeadbeefdeadbeefdeadbeef"
			copy.Schedule = &schedule
		case "missing attempt":
			copy.Attempts = nil
		case "unexpected extra attempt":
			copy.Attempts = []TADAttempt{view.Attempts[0], view.Attempts[0]}
		}
		if copy.Valid() {
			t.Fatalf("accepted %s in a daemon reply", fault)
		}
	}
}
