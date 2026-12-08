package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

var probeFixtureRoute = config.Route{Harness: config.Codex, Model: "fixture"}
var probeFixtureCommit = strings.Repeat("b", 40)

func fixtureProbeCandidate(script string) *ProbeCandidate {
	return &ProbeCandidate{
		Script: script, Sources: []ProbeSource{{"delivery.md", strings.Repeat("c", 40)}},
		Services: []string{"service"}, Environments: []string{"production"},
		Observations: []string{"Pinned source names deployment service"}, Gaps: []string{"Credentials unverified"},
		GapRequirements: []ProbeGapRequirement{{Index: 1, Gap: "Credentials unverified", Kind: ProbeGapRuntimeUntested}},
		Syntax:          "passed", Protocol: ProbeProtocol,
	}
}

func startFixtureProbe(t *testing.T, ledger *Reservations, owner project.ID) ProbeRun {
	t.Helper()
	run, created, err := ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	require(t, err)
	if !created {
		t.Fatalf("probe %s was not newly admitted", run.ID)
	}
	return run
}

func finishFixtureProbe(t *testing.T, local *Local, run ProbeRun, script string) ProbeView {
	t.Helper()
	_, err := local.UpdateProbe(run.ProjectID, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	_, err = local.UpdateProbe(run.ProjectID, run.ID, ProbeLaunching, ProbeReady, "", fixtureProbeCandidate(script), "child-reaped-group-absent")
	require(t, err)
	view, err := local.ShowProbe(run.ProjectID, run.ID)
	require(t, err)
	if view.Token == "" {
		t.Fatalf("no versioned candidate token: %+v", view)
	}
	return view
}

func TestProbeLedgerScopeHistoryAndTampering(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	createProject(t, local, owner)
	createProject(t, local, other)
	ledger := local.Reservations(reservationSettings(t, ""))
	_, err := local.ShowProbe(owner, "")
	assertError(t, err, ErrNotFound)

	first := startFixtureProbe(t, ledger, owner)
	replay, created, err := ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	require(t, err)
	if created || replay.ID != first.ID {
		t.Fatalf("active run replay produced another attempt: %+v", replay)
	}
	firstView := finishFixtureProbe(t, local, first, "#!/bin/sh\n# exact bytes\n")
	_, err = local.AcceptProbe(other, first.ID, firstView.Token)
	assertError(t, err, ErrNotFound)
	accepted, err := local.AcceptProbe(owner, first.ID, firstView.Token)
	require(t, err)
	retry, err := local.AcceptProbe(owner, first.ID, firstView.Token)
	require(t, err)
	if accepted.Accepted == nil || retry.Accepted == nil || *accepted.Accepted != *retry.Accepted || retry.Accepted.Version != 1 {
		t.Fatalf("lost acceptance response changed version: %+v and %+v", accepted, retry)
	}
	_, err = local.AcceptProbe(owner, first.ID, "wrong")
	assertError(t, err, ErrConflict)

	second := startFixtureProbe(t, ledger, owner)
	secondView := finishFixtureProbe(t, local, second, "#!/bin/sh\n# second reviewed version\n")
	_, err = local.AcceptProbe(owner, first.ID, firstView.Token)
	assertError(t, err, ErrConflict)
	third := startFixtureProbe(t, ledger, owner)
	thirdView := finishFixtureProbe(t, local, third, "#!/bin/sh\n# third reviewed version\n")
	_, err = local.AcceptProbe(owner, second.ID, secondView.Token)
	assertError(t, err, ErrConflict)

	namespace := probeRuns + string(owner)
	row, err := db.Get(namespace, string(third.ID))
	require(t, err)
	edited := thirdView.ProbeRun
	edited.Candidate = fixtureProbeCandidate("#!/bin/sh\n# altered bytes\n")
	body, err := json.Marshal(edited)
	require(t, err)
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: string(third.ID), Value: body}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("alter candidate")}}))
	_, err = local.AcceptProbe(owner, third.ID, thirdView.Token)
	assertError(t, err, store.ErrCorrupt)
	view, err := local.ShowProbe(owner, first.ID)
	require(t, err)
	if view.Current == nil || view.Current.RunID != first.ID || view.Candidate.Script != "#!/bin/sh\n# exact bytes\n" {
		t.Fatalf("tampering displaced the accepted version: %+v", view)
	}

	require(t, db.Write([]store.Change{{Namespace: namespace, Key: string(third.ID), Value: row}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("restore candidate")}}))
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			_, err := local.AcceptProbe(owner, third.ID, thirdView.Token)
			if err != nil && err != ErrConflict {
				t.Errorf("concurrent acceptance: %v", err)
			}
		})
	}
	wg.Wait()
	view, err = local.ShowProbe(owner, third.ID)
	require(t, err)
	if view.Current == nil || view.Current.Version != 2 || view.Current.RunID != third.ID {
		t.Fatalf("concurrent acceptance did not commit exactly one new version: %+v", view)
	}
	historical, err := local.ShowProbe(owner, first.ID)
	require(t, err)
	if historical.Accepted == nil || historical.Accepted.Version != 1 || historical.Digest != firstView.Digest {
		t.Fatalf("acceptance lost historical version: %+v", historical)
	}
}

func TestProbeCapacityAndRestart(t *testing.T) {
	local, db := backendFixture(t)
	owner, other := projectID(1), projectID(2)
	enableReservations(t, local, owner)
	enableReservations(t, local, other)
	task := createTask(t, local, owner)
	peer := createTask(t, local, other)
	cfg := reservationSettings(t, fmt.Sprintf(`{"version":1,"global_concurrency":1,"projects":{%q:{"concurrency":1}}}`, owner))
	ledger := local.Reservations(cfg)
	claim := takeReservation(t, ledger, task)
	_, _, err := ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrReservationCapacity)
	_, _, err = ledger.BeginProbe(other, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrReservationCapacity)
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)
	_, taskHeadBefore, err := readReservationHead(db)
	require(t, err)

	prepared := startFixtureProbe(t, ledger, owner)
	_, err = ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, ErrReservationCapacity)
	_, err = ledger.Reserve(other, peer.ID, peer.Revision)
	assertError(t, err, ErrReservationCapacity)
	var cleaned []RunID
	require(t, local.RecoverProbes(t.Context(), func(p ProbeRun) { cleaned = append(cleaned, p.ID) }))
	view, err := local.ShowProbe(owner, prepared.ID)
	require(t, err)
	if view.State != ProbeInterrupted || len(cleaned) != 1 || cleaned[0] != prepared.ID {
		t.Fatalf("unlaunched attempt did not interrupt cleanly: view %+v cleanup %v", view, cleaned)
	}
	launched := startFixtureProbe(t, ledger, owner)
	_, err = local.UpdateProbe(owner, launched.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	require(t, local.RecoverProbes(t.Context(), func(p ProbeRun) {
		if p.ID == launched.ID {
			t.Error("uncertain native run released its owned workspace")
		}
	}))
	view, err = local.ShowProbe(owner, launched.ID)
	require(t, err)
	if view.State != ProbeUncertain || view.Token != "" {
		t.Fatalf("lost launch proof did not stay uncertain: %+v", view)
	}
	replay, created, err := ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	require(t, err)
	if created || replay.ID != launched.ID {
		t.Fatalf("uncertain launch allowed a duplicate: %+v", replay)
	}
	_, err = ledger.Reserve(other, peer.ID, peer.Revision)
	assertError(t, err, ErrReservationCapacity)
	_, taskHeadAfter, err := readReservationHead(db)
	require(t, err)
	if string(taskHeadBefore) != string(taskHeadAfter) {
		t.Fatal("probe lifecycle altered task claim generation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assertError(t, local.RecoverProbes(ctx, func(ProbeRun) { t.Error("cleanup on canceled restart") }), context.Canceled)
}

func TestProbeLedgerRejectsInvalidData(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	_, _, err := ledger.BeginProbe(project.ID("bad"), probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrInvalid)
	_, _, err = ledger.BeginProbe(projectID(2), probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrNotFound)
	_, _, err = ledger.BeginProbe(owner, config.Route{}, probeFixtureCommit)
	assertError(t, err, ErrInvalid)
	run := startFixtureProbe(t, ledger, owner)
	_, err = local.ShowProbe(owner, "bad")
	assertError(t, err, ErrInvalid)
	_, err = local.AcceptProbe(owner, run.ID, "")
	assertError(t, err, ErrInvalid)
	_, err = local.AcceptProbe(owner, run.ID, "not-ready")
	assertError(t, err, ErrConflict)
	_, err = local.UpdateProbe(owner, "bad", ProbePrepared, ProbeLaunching, "", nil, "")
	assertError(t, err, ErrInvalid)
	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeReady, "", nil, "")
	assertError(t, err, ErrConflict)
	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeFailed, "", nil, "child-reaped-group-absent")
	assertError(t, err, ErrInvalid)
	bad := fixtureProbeCandidate("#!/bin/sh\n")
	bad.Gaps = []string{"control\x1b"}
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeFailed, "failed", bad, "child-reaped-group-absent")
	assertError(t, err, ErrInvalid)
	bad = fixtureProbeCandidate("#!/bin/sh\n")
	bad.Sources[0].Blob = "invalid"
	if bad.Valid() {
		t.Fatal("non-Git source evidence passed validation")
	}
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeCanceled, "stopped", nil, "child-reaped-group-absent")
	require(t, err)
	_, err = local.UpdateProbe(owner, run.ID, ProbeCanceled, ProbePrepared, "", nil, "")
	assertError(t, err, ErrConflict)

	namespace, key := probeHeads, string(owner)
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte("malformed")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("bad head")}}))
	_, err = local.ShowProbe(owner, "")
	assertError(t, err, store.ErrCorrupt)
	_, _, err = ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, store.ErrCorrupt)
	assertError(t, local.RecoverProbes(t.Context(), func(ProbeRun) { t.Error("cleanup corrupt run") }), store.ErrCorrupt)
}

func TestProbeLedgerClockFailsBeforeMutation(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	run := startFixtureProbe(t, ledger, owner)
	view := finishFixtureProbe(t, local, run, "#!/bin/sh\n")
	local.now = func() time.Time { return time.Time{} }
	_, err := local.AcceptProbe(owner, run.ID, view.Token)
	assertError(t, err, ErrInvalid)
	_, _, err = ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrInvalid)
}

func TestProbeLedgerStorageFaultsPreserveCapacityAndVersions(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	change := func(namespace, key string, value []byte) {
		t.Helper()
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: value, Delete: value == nil}},
			[]store.NewEvent{{Namespace: "fixture", Data: []byte("fault or restoration")}}))
	}
	begin := func(want error) {
		t.Helper()
		_, _, err := ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
		assertError(t, err, want)
	}

	change(probeActiveCount, probeCountKey, []byte("invalid"))
	begin(store.ErrCorrupt)
	task := createTask(t, local, owner)
	_, err := ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, store.ErrCorrupt)
	change(probeActiveCount, probeCountKey, nil)
	change(reservationHeadNamespace, reservationHeadKey, []byte("invalid"))
	begin(store.ErrCorrupt)
	change(reservationHeadNamespace, reservationHeadKey, nil)
	claim := takeReservation(t, ledger, task)
	activeKey := reservationActiveKey(owner, task.ID)
	change(reservationActiveNamespace, activeKey, nil)
	begin(store.ErrCorrupt)
	change(reservationActiveNamespace, activeKey, []byte(claim.ID))
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)

	run := startFixtureProbe(t, ledger, owner)
	_, err = local.UpdateProbe(owner, RunID("run_"+newID()), ProbePrepared, ProbeLaunching, "", nil, "")
	assertError(t, err, ErrNotFound)
	key := string(owner)
	savedHead, err := db.Get(probeHeads, key)
	require(t, err)
	change(probeHeads, key, []byte("bad"))
	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	assertError(t, err, store.ErrCorrupt)
	_, err = ledger.Reserve(owner, task.ID, task.Revision)
	assertError(t, err, store.ErrCorrupt)
	change(probeHeads, key, savedHead)
	now := local.now
	local.now = func() time.Time { return time.Time{} }
	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	assertError(t, err, ErrInvalid)
	local.now = now

	_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeLaunching, "", nil, "")
	require(t, err)
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeReady, "", fixtureProbeCandidate("#!/bin/sh\n"), "")
	assertError(t, err, ErrConflict)
	change(probeActiveCount, probeCountKey, []byte("0"))
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeReady, "", fixtureProbeCandidate("#!/bin/sh\n"), "child-reaped-group-absent")
	assertError(t, err, store.ErrCorrupt)
	change(probeActiveCount, probeCountKey, []byte("1"))
	_, err = local.UpdateProbe(owner, run.ID, ProbeLaunching, ProbeReady, "", fixtureProbeCandidate("#!/bin/sh\n"), "child-reaped-group-absent")
	require(t, err)
	change(probeHeads, key, savedHead)
	begin(store.ErrCorrupt)
	_, err = local.ShowProbe(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	var head probeHead
	require(t, json.Unmarshal(savedHead, &head))
	head.Active = false
	restoredHead, err := json.Marshal(head)
	require(t, err)
	change(probeHeads, key, restoredHead)

	view, err := local.ShowProbe(owner, run.ID)
	require(t, err)
	namespace := probeVersions + key
	change(namespace, "1", []byte("occupied"))
	_, err = local.AcceptProbe(owner, run.ID, view.Token)
	assertError(t, err, store.ErrCorrupt)
	change(namespace, "1", nil)
	local.now = func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }
	_, err = local.AcceptProbe(owner, run.ID, view.Token)
	assertError(t, err, ErrInvalid)
	local.now = now
	accepted, err := local.AcceptProbe(owner, run.ID, view.Token)
	require(t, err)
	versionRaw, err := json.Marshal(accepted.Accepted)
	require(t, err)
	change(namespace, "1", nil)
	_, err = local.ShowProbe(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	change(namespace, "1", versionRaw)
	change(namespace, string(run.ID), []byte("invalid"))
	_, err = local.ShowProbe(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	edited := *accepted.Accepted
	edited.Digest = strings.Repeat("0", 64)
	mismatched, err := json.Marshal(edited)
	require(t, err)
	change(namespace, string(run.ID), mismatched)
	_, err = local.ShowProbe(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	change(namespace, string(run.ID), versionRaw)

	_, err = local.ShowProbe(projectID(2), run.ID)
	assertError(t, err, ErrNotFound)
	invalid := run
	invalid.State, invalid.Reason = ProbeFailed, "unsafe\x1b"
	if invalid.Valid() {
		t.Fatal("invalid persisted diagnostics passed validation")
	}
	invalid.State, invalid.Reason = "optimistic", ""
	if invalid.Valid() {
		t.Fatal("unknown state passed validation")
	}
	candidate := fixtureProbeCandidate("#!/bin/sh\n")
	candidate.Services = nil
	if candidate.Valid() {
		t.Fatal("missing required evidence group passed validation")
	}
}

func TestProbeRecoveryPaginatesAndReportsStorageFailure(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, ""))
	var old RunID
	for i := range MaxPageSize + 1 {
		id := projectID(i + 2)
		createProject(t, local, id)
		run := startFixtureProbe(t, ledger, id)
		_, err := local.UpdateProbe(id, run.ID, ProbePrepared, ProbeCanceled, "fixture ended", nil, "")
		require(t, err)
		run = startFixtureProbe(t, ledger, owner)
		if i == 0 {
			old = run.ID
		}
		_, err = local.UpdateProbe(owner, run.ID, ProbePrepared, ProbeCanceled, "fixture ended", nil, "")
		require(t, err)
	}
	total := 0
	require(t, local.RecoverProbes(t.Context(), func(ProbeRun) { total++ }))
	if total != 2*(MaxPageSize+1) {
		t.Fatalf("restart omitted history pages: cleaned %d runs", total)
	}
	ctx, cancel := context.WithCancel(t.Context())
	assertError(t, local.recoverProbeCheckouts(ctx, owner, func(ProbeRun) { cancel() }), context.Canceled)

	run := startFixtureProbe(t, ledger, owner)
	require(t, db.Write([]store.Change{{Namespace: probeActiveCount, Key: probeCountKey, Value: []byte("0")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("lost capacity count")}}))
	assertError(t, local.RecoverProbes(t.Context(), func(ProbeRun) {}), store.ErrCorrupt)
	_, err := local.ShowProbe(owner, run.ID)
	require(t, err)
	require(t, db.Write([]store.Change{
		{Namespace: probeRuns + string(owner), Key: string(old), Value: []byte("invalid")},
		{Namespace: probeActiveCount, Key: probeCountKey, Value: []byte("1")},
	}, []store.NewEvent{{Namespace: "fixture", Data: []byte("broken historical run record")}}))
	assertError(t, local.RecoverProbes(t.Context(), func(ProbeRun) {}), store.ErrCorrupt)
	assertError(t, local.recoverProbeCheckouts(t.Context(), owner, func(ProbeRun) {}), store.ErrCorrupt)
	require(t, db.Close())
	if err := local.RecoverProbes(t.Context(), func(ProbeRun) {}); err == nil {
		t.Fatal("closed store recovery returned no error")
	}
	if err := local.recoverProbeCheckouts(t.Context(), owner, func(ProbeRun) {}); err == nil {
		t.Fatal("closed store checkout recovery returned no error")
	}
}

func TestProbeAdmissionFencesTaskSnapshotAcrossAbsentHeads(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	ledger := local.Reservations(reservationSettings(t, `{"version":1,"global_concurrency":1}`))
	var probe ProbeRun
	_, selected, err := ledger.SelectInvestigation(owner, nil, func(got Task) error {
		if got.ID != task.ID {
			t.Fatalf("wrong task selected: %+v", got)
		}
		probe = startFixtureProbe(t, ledger, owner)
		return nil
	})
	assertError(t, err, ErrConflict)
	_, raw, err := readReservationHead(db)
	require(t, err)
	if selected || raw != nil {
		t.Fatal("stale task read created a claim at an absent task head")
	}
	_, err = local.UpdateProbe(owner, probe.ID, ProbePrepared, ProbeCanceled, "fixture ended", nil, "")
	require(t, err)
	claim := takeReservation(t, ledger, task)
	_, _, err = ledger.BeginProbe(owner, probeFixtureRoute, probeFixtureCommit)
	assertError(t, err, ErrReservationCapacity)
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)
	_ = startFixtureProbe(t, ledger, owner)
}

func TestProbeAcceptanceTokenBindsReviewedProvenance(t *testing.T) {
	for _, scenario := range []struct {
		name string
		edit func(*ProbeRun)
	}{
		{name: "new run at same revision"},
		{name: "different project"},
		{name: "changed pinned commit", edit: func(run *ProbeRun) {
			run.Commit = strings.Repeat("d", 40)
		}},
		{name: "changed harness", edit: func(run *ProbeRun) {
			run.Route.Harness = config.ClaudeCode
		}},
		{name: "changed model", edit: func(run *ProbeRun) {
			run.Route.Model = "other-fixture"
		}},
		{name: "changed evidence with matching digest", edit: func(run *ProbeRun) {
			run.Candidate.Observations[0] = "Different evidence for the same script bytes"
			run.Digest = run.candidateDigest()
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner, target := projectID(1), projectID(1)
			createProject(t, local, owner)
			if scenario.name == "different project" {
				target = projectID(2)
				createProject(t, local, target)
			}
			ledger := local.Reservations(reservationSettings(t, ""))
			const script = "#!/bin/sh\n# exact reviewed bytes\n"
			reviewed := finishFixtureProbe(t, local, startFixtureProbe(t, ledger, owner), script)
			current := reviewed
			if scenario.edit == nil {
				current = finishFixtureProbe(t, local, startFixtureProbe(t, ledger, target), script)
			} else {
				edited := fixtureProbeCandidate(script)
				run := reviewed.ProbeRun
				run.Candidate = edited
				scenario.edit(&run)
				raw, err := json.Marshal(run)
				require(t, err)
				require(t, db.Write([]store.Change{{Namespace: probeRuns + string(target), Key: string(run.ID), Value: raw}},
					[]store.NewEvent{{Namespace: "fixture", Data: []byte("replace reviewable provenance")}}))
				current, err = local.ShowProbe(target, run.ID)
				require(t, err)
			}
			before, err := db.Events(0, 100)
			require(t, err)
			_, err = local.AcceptProbe(target, current.ID, reviewed.Token)
			assertError(t, err, ErrConflict)
			after, err := db.Events(0, 100)
			require(t, err)
			stillReviewable, err := local.ShowProbe(target, current.ID)
			require(t, err)
			if len(after) != len(before) || stillReviewable.Accepted != nil || stillReviewable.Current != nil ||
				stillReviewable.Token == "" || stillReviewable.Token != current.Token {
				t.Fatalf("rejected decision changed acceptance state: %+v, events %d -> %d", stillReviewable, len(before), len(after))
			}

			accepted, err := local.AcceptProbe(target, current.ID, current.Token)
			require(t, err)
			retry, err := local.AcceptProbe(target, current.ID, current.Token)
			require(t, err)
			events, err := db.Events(0, 100)
			require(t, err)
			if accepted.Accepted == nil || retry.Accepted == nil || *accepted.Accepted != *retry.Accepted ||
				accepted.Accepted.Version != 1 || accepted.Accepted.RunID != current.ID ||
				len(events) != len(before)+1 || events[len(before)].Namespace != "deployment.probe.accepted" {
				t.Fatalf("current review and same-run retry failed to commit exactly one decision: %+v, %+v", accepted, retry)
			}
		})
	}
}
