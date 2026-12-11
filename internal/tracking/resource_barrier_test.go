package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func TestResourceJournalFencesLaunch(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "resources.db"))
	at := time.Date(2026, 7, 5, 14, 0, 0, 0, time.UTC)
	local := NewLocal(db, func() time.Time { return at })
	owner := projectID(1)
	enableReservations(t, local, owner)
	task := createTask(t, local, owner)
	claim, err := local.Reservations(reservationSettings(t, `{"version":1}`)).Reserve(owner, task.ID, task.Revision)
	require(t, err)
	run := bindFixtureRun(t, local, claim)
	data := fmt.Appendf(nil, `{"project_id":%q,"run_id":%q,"data_dir":"/synthetic/data","common_dir":"/synthetic/.git","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","shared":[],"token":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","state":"creating","revision":1,"updated_at":%q}`, owner, run.ID, at.Format(time.RFC3339Nano))
	require(t, db.WriteIf(nil, []store.Change{{Namespace: "execution.resources." + string(owner), Key: string(run.ID), Value: data}},
		[]store.NewEvent{{Namespace: "execution.resources", Data: data}}))
	_, grant, err := local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
	assertError(t, err, ErrConflict)
	assertEqual(t, grant, false)
	stored, err := local.GetRun(owner, run.ID)
	require(t, err)
	assertEqual(t, stored, run)
}

func TestResourceJournalAtomicLaunchAndRemoval(t *testing.T) {
	for _, scenario := range []string{"absent", "removal wins", "intent wins", "competing lease", "closing store"} {
		t.Run(scenario, func(t *testing.T) {
			local, db, _, task, claim := runFixture(t)
			owner := task.ProjectID
			run := bindFixtureRun(t, local, claim)
			spec := resourceFixtureSpec()
			var bundle RunResources
			if strings.Contains(scenario, "wins") {
				var err error
				bundle, err = local.BeginRunResources(owner, run.ID, spec)
				require(t, err)
				bundle, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
				require(t, err)
			}
			var competitor Run
			if scenario == "competing lease" {
				another := projectID(2)
				enableReservations(t, local, another)
				task := createTask(t, local, another)
				other, err := local.Reservations(reservationSettings(t, `{"version":1}`)).Reserve(another, task.ID, task.Revision)
				require(t, err)
				competitor = bindFixtureRun(t, local, other)
			}
			entered, unblock := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-unblock:
				default:
					close(unblock)
				}
			}()
			delayed := NewLocal(db, func() time.Time {
				close(entered)
				<-unblock
				return fixtureTime
			})
			result := make(chan error, 1)
			go func() {
				var err error
				switch scenario {
				case "intent wins":
					_, err = delayed.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
				case "competing lease", "closing store":
					_, err = delayed.BeginRunResources(owner, run.ID, spec)
				default:
					_, _, err = delayed.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
				}
				result <- err
			}()
			select {
			case <-entered:
			case early := <-result:
				t.Fatalf("mutation returned before observing its CAS snapshot: %v", early)
			case <-t.Context().Done():
				t.Fatal("timed out waiting for CAS observation")
			}
			var err error
			switch scenario {
			case "absent":
				_, err = local.BeginRunResources(owner, run.ID, spec)
			case "removal wins":
				_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesRemoving, bundle.Worktree)
			case "intent wins":
				_, granted, intentErr := local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
				require(t, intentErr)
				assertEqual(t, granted, true)
			case "competing lease":
				_, err = local.BeginRunResources(competitor.ProjectID, competitor.ID, ResourceSpec{
					DataDir: spec.DataDir, CommonDir: "/synthetic/other/.git", Commit: spec.Commit, Shared: []string{"db:shared"},
				})
			case "closing store":
				err = db.Close()
			}
			require(t, err)
			close(unblock)
			if scenario == "closing store" {
				assertError(t, <-result, store.ErrClosed)
				return
			}
			assertError(t, <-result, ErrConflict)
			if scenario == "competing lease" {
				_, err := local.GetRunResources(owner, run.ID)
				assertError(t, err, ErrNotFound)
				value, err := db.Get(resourceLeaseNamespace, "tcp:8080")
				require(t, err)
				assertEqual(t, value, []byte(nil))
			}
		})
	}
}

func TestResourceJournalValidationAndCorruption(t *testing.T) {
	local, db, _, task, claim := runFixture(t)
	owner := task.ProjectID
	run := bindFixtureRun(t, local, claim)
	spec := resourceFixtureSpec()
	_, err := local.BeginRunResources("", run.ID, spec)
	assertError(t, err, ErrInvalid)
	_, err = local.BeginRunResources(owner, runIDForClaim(ClaimID("missing")), spec)
	assertError(t, err, ErrNotFound)
	for _, invalid := range []ResourceSpec{
		{DataDir: "./relative", CommonDir: spec.CommonDir, Commit: spec.Commit},
		{DataDir: spec.DataDir, CommonDir: spec.CommonDir, Commit: strings.Repeat("g", 40)},
		{DataDir: spec.DataDir, CommonDir: spec.CommonDir, Commit: spec.Commit, Shared: []string{"same", "same"}},
		{DataDir: spec.DataDir, CommonDir: spec.CommonDir, Commit: spec.Commit, Shared: []string{"spaces invalid"}},
	} {
		_, err := local.BeginRunResources(owner, run.ID, invalid)
		assertError(t, err, ErrInvalid)
	}
	invalidClock := NewLocal(db, func() time.Time { return time.Time{} })
	_, err = invalidClock.BeginRunResources(owner, run.ID, spec)
	assertError(t, err, ErrInvalid)
	_, err = local.GetRunResources("", run.ID)
	assertError(t, err, ErrInvalid)
	_, err = local.AdvanceRunResources(owner, run.ID, 1, ResourcesReady, resourceFixtureProof())
	assertError(t, err, ErrNotFound)
	_, err = local.AdvanceRunResources(owner, run.ID, 0, ResourcesReady, nil)
	assertError(t, err, ErrInvalid)
	bundle, err := local.BeginRunResources(owner, run.ID, spec)
	require(t, err)
	assertEqual(t, bundle.Shared, []string{"db:shared", "tcp:8080"})
	_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReleased, nil)
	assertError(t, err, ErrConflict)
	_, err = invalidClock.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	assertError(t, err, ErrInvalid)
	_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, nil)
	assertError(t, err, ErrConflict)
	ready, err := local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, err = local.AdvanceRunResources(owner, run.ID, ready.Revision, ResourcesRemoving, nil)
	assertError(t, err, ErrConflict)
	other := resourceFixtureProof()
	other.Name = "checkout1"
	_, err = local.AdvanceRunResources(owner, run.ID, ready.Revision, ResourcesRemoving, other)
	assertError(t, err, ErrConflict)
	_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesRemoving, ready.Worktree)
	assertError(t, err, ErrConflict)
	_, err = local.AdvanceRunResources(owner, run.ID, ready.Revision, "unexpected", ready.Worktree)
	assertError(t, err, ErrConflict)
	_, err = local.publishResources(RunResources{UpdatedAt: time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)}, nil, nil)
	assertError(t, err, ErrInvalid)

	key := string(run.ID)
	before, err := db.Get(resourceNamespace(owner), key)
	require(t, err)
	for _, corrupt := range [][]byte{
		[]byte(`{"state":"ready","state":"creating"}`),
		[]byte(strings.Replace(string(before), `"state":"ready"`, `"state":"bad"`, 1)),
		[]byte(strings.Replace(string(before), `"revision":2`, `"revision":1`, 1)),
	} {
		replaceEligibilityRow(t, db, resourceNamespace(owner), key, corrupt)
		_, err := local.GetRunResources(owner, run.ID)
		assertError(t, err, store.ErrCorrupt)
		expectRunIntentError(t, local, owner, run.ID, run.Revision, nil, store.ErrCorrupt)
	}
	replaceEligibilityRow(t, db, resourceNamespace(owner), key, before)
	replaceEligibilityRow(t, db, resourceLeaseNamespace, "db:shared", []byte("foreign"))
	_, err = local.GetRunResources(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	otherTask := createTask(t, local, owner)
	otherClaim, err := local.Reservations(reservationSettings(t, `{"version":1}`)).Reserve(owner, otherTask.ID, otherTask.Revision)
	require(t, err)
	otherRun := bindFixtureRun(t, local, otherClaim)
	_, err = local.BeginRunResources(owner, otherRun.ID, spec)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, resourceLeaseNamespace, "db:shared", resourceLeaseOwner(owner, run.ID))
	replaceEligibilityRow(t, db, resourceLeaseNamespace, "db:extra", resourceLeaseOwner(owner, run.ID))
	spec.Shared = []string{"db:extra"}
	_, err = local.BeginRunResources(owner, otherRun.ID, spec)
	assertError(t, err, store.ErrCorrupt)
	_, otherGrant, err := local.RecordLaunchIntent(owner, otherRun.ID, otherRun.Revision, nil)
	require(t, err)
	assertEqual(t, otherGrant, true)
	spec.Shared = nil
	_, err = local.BeginRunResources(owner, otherRun.ID, spec)
	assertError(t, err, ErrConflict)
	_, grant, err := local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
	require(t, err)
	assertEqual(t, grant, true)
	bundleRaw, err := json.Marshal(bundle)
	require(t, err)
	replaceEligibilityRow(t, db, resourceNamespace(owner), key, bundleRaw)
	_, err = local.GetRunResources(owner, run.ID)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, runNamespace(owner), key, []byte(`{}`))
	_, err = local.AdvanceRunResources(owner, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	assertError(t, err, store.ErrCorrupt)
}

func resourceFixtureSpec() ResourceSpec {
	return ResourceSpec{DataDir: "/synthetic/data", CommonDir: "/synthetic/git", Commit: strings.Repeat("a", 40), Shared: []string{"tcp:8080", "db:shared"}}
}

func resourceFixtureProof() *WorktreeIdentity {
	return &WorktreeIdentity{Checkout: FileIdentity{Device: 1, Inode: 2}, Admin: FileIdentity{Device: 1, Inode: 3}, Name: "checkout"}
}

func TestArchivedProbeWorkspaceRemainsReadableWithoutMutation(t *testing.T) {
	local, db := backendFixture(t)
	spec := resourceFixtureSpec()
	spec.Shared = []string{}
	digest := sha256.Sum256([]byte(spec.CommonDir))
	owner := project.ID(hex.EncodeToString(digest[:]))
	createProject(t, local, owner)
	id := RunID("run_" + strings.Repeat("a", 32))
	probe := ProbeRun{ProjectID: owner, ID: id, Commit: spec.Commit, State: ProbePrepared,
		Route: config.Route{Harness: config.Codex}, CreatedAt: fixtureTime, UpdatedAt: fixtureTime}
	raw, err := json.Marshal(probe)
	require(t, err)
	require(t, db.Write([]store.Change{
		{Namespace: probeRuns + string(owner), Key: string(id), Value: raw},
		{Namespace: projectRepositoryNamespace, Key: string(owner), Value: []byte(spec.CommonDir)},
	}, []store.NewEvent{{Namespace: "fixture"}}))

	_, err = local.BeginRunResources(owner, id, spec)
	assertError(t, err, ErrNotFound)

	bundle := RunResources{ProjectID: owner, RunID: id, ResourceSpec: spec, Token: strings.Repeat("b", 32),
		State: ResourcesReady, Revision: 2, UpdatedAt: fixtureTime, Worktree: resourceFixtureProof()}
	raw, err = json.Marshal(bundle)
	require(t, err)
	overwriteHistory(t, db, resourceNamespace(owner), string(id), raw)
	got, err := local.GetRunResources(owner, id)
	require(t, err)
	assertEqual(t, got, bundle)
	assertError(t, local.CheckRunResourceRemoval(owner, id), ErrNotFound)
	_, err = local.AdvanceRunResources(owner, id, bundle.Revision, ResourcesRemoving, bundle.Worktree)
	assertError(t, err, store.ErrCorrupt)
	got, err = local.GetRunResources(owner, id)
	require(t, err)
	assertEqual(t, got, bundle)
}
