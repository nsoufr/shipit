package tracking

import (
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type sweepFixture struct {
	local  *Local
	db     *store.Store
	ledger *Reservations
	owner  project.ID
}

func newSweepFixture(t *testing.T) sweepFixture {
	t.Helper()
	local, db, ledger, task, _ := runFixture(t)
	return sweepFixture{local: local, db: db, ledger: ledger, owner: task.ProjectID}
}

// readyRun binds a run whose resources are journaled ready under its own lease.
func (f sweepFixture) readyRun(t *testing.T, lease string) (Run, RunResources) {
	t.Helper()
	task := createTask(t, f.local, f.owner)
	claim := takeReservation(t, f.ledger, task)
	run := bindFixtureRun(t, f.local, claim)
	spec := resourceFixtureSpec()
	spec.Shared = []string{"db:" + lease}
	bundle, err := f.local.BeginRunResources(f.owner, run.ID, spec)
	require(t, err)
	bundle, err = f.local.AdvanceRunResources(f.owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	return run, bundle
}

// launchedRun records a managed launch and, with an outcome, its completion.
func (f sweepFixture) launchedRun(t *testing.T, lease string, outcome HarnessOutcome) (Run, RunResources) {
	t.Helper()
	run, bundle := f.readyRun(t, lease)
	run, launch, err := f.local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
	require(t, err)
	if outcome == "" {
		return run, bundle
	}
	completion := HarnessCompletion{Outcome: outcome, Stdout: HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}}
	if outcome != HarnessUncertain {
		exit := 1
		completion.ExitCode = &exit
	}
	_, err = f.local.FinishHarnessExecution(launch, completion)
	require(t, err)
	return run, bundle
}

// resourceRow journals a creating resource record for a run that has no run record.
func (f sweepFixture) resourceRow(t *testing.T, id RunID) store.Change {
	t.Helper()
	row := RunResources{ProjectID: f.owner, RunID: id, ResourceSpec: resourceFixtureSpec(),
		Token: newID(), State: ResourcesCreating, Revision: 1, UpdatedAt: fixtureTime}
	row.Shared = []string{}
	raw, err := json.Marshal(row)
	require(t, err)
	return store.Change{Namespace: resourceNamespace(f.owner), Key: string(id), Value: raw}
}

func TestReleasableRunResourcesRejectsInvalidInputs(t *testing.T) {
	f := newSweepFixture(t)
	_, err := f.local.ReleasableRunResources("")
	assertError(t, err, ErrInvalid)
	_, err = f.local.releasableRunResources(f.owner, 0)
	assertError(t, err, store.ErrInvalid)
}

func TestReleasableRunResourcesListsOnlyFinishedRetainedRuns(t *testing.T) {
	f := newSweepFixture(t)
	finished, _ := f.launchedRun(t, "finished", HarnessExitFailed)
	f.launchedRun(t, "uncertain", HarnessUncertain)
	f.launchedRun(t, "running", "")
	f.readyRun(t, "prepared")
	released, bundle := f.launchedRun(t, "released", HarnessExitFailed)
	bundle, err := f.local.AdvanceRunResources(f.owner, released.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
	require(t, err)
	_, err = f.local.AdvanceRunResources(f.owner, released.ID, bundle.Revision, ResourcesReleased, bundle.Worktree)
	require(t, err)

	ids, err := f.local.ReleasableRunResources(f.owner)
	require(t, err)
	assertEqual(t, ids, []RunID{finished.ID})

	// A probe's resource row is skipped. A resource row without any run
	// record and an undecodable row are reported alongside the result.
	probeID := RunID("run_" + strings.Repeat("a", 32))
	probe := ProbeRun{ProjectID: f.owner, ID: probeID, Commit: resourceFixtureSpec().Commit, State: ProbePrepared,
		Route: config.Route{Harness: config.Codex}, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
	rawProbe, err := json.Marshal(probe)
	require(t, err)
	require(t, f.db.Write([]store.Change{
		{Namespace: probeRuns + string(f.owner), Key: string(probeID), Value: rawProbe},
		f.resourceRow(t, probeID),
	}, []store.NewEvent{{Namespace: "sweep.fixture"}}))
	ids, err = f.local.releasableRunResources(f.owner, 1)
	require(t, err)
	assertEqual(t, ids, []RunID{finished.ID})

	require(t, f.db.Write([]store.Change{
		f.resourceRow(t, RunID("run_"+strings.Repeat("b", 32))),
		{Namespace: resourceNamespace(f.owner), Key: "run_" + strings.Repeat("c", 32), Value: []byte("not a record")},
	}, []store.NewEvent{{Namespace: "sweep.fixture"}}))
	ids, err = f.local.releasableRunResources(f.owner, 1)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, ids, []RunID{finished.ID})
}

func TestReleasableRunResourcesReportsUnreadableRuns(t *testing.T) {
	f := newSweepFixture(t)
	finished, _ := f.launchedRun(t, "finished", HarnessExitFailed)
	require(t, f.db.Write([]store.Change{
		{Namespace: runBindingNamespace(f.owner), Key: string(finished.ClaimID), Delete: true},
	}, []store.NewEvent{{Namespace: "sweep.fixture"}}))
	ids, err := f.local.ReleasableRunResources(f.owner)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, len(ids), 0)
}
