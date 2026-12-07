package tracking

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

type buildLedgerFixture struct {
	local     *Local
	db        *store.Store
	artifacts *Artifacts
	task      Task
	claim     Reservation
	run       Run
	spec      BuildSpec
}

func newBuildLedgerFixture(t *testing.T) buildLedgerFixture {
	t.Helper()
	local, db, artifacts, repository, source, task := repositoryHandoffFixture(t)
	review := releaseReviewFixture(t, local, task, source, planArtifact(t, artifacts, task))
	task, _, err := local.RecordHumanDecisionWithSource(task.ProjectID, task.ID, task.Revision, review, repository)
	require(t, err)
	enableEligibilityProject(t, local, task.ProjectID)
	claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
	spec := BuildSpec{Route: config.Route{Harness: config.Codex, Model: "exact"}, Repository: repository,
		Source: source, GraphRevision: review.Review.GraphRevision, BaseSHA: source,
		SCM: config.BuildSCM{Repository: scm.Repository{Owner: "example", Name: "project", ID: 22},
			BaseBranch: "main", AuthorID: 31, TokenEnv: "SHIPIT_BUILD_TOKEN_FIXTURE"}}
	run, err := local.BindBuild(claim, spec)
	require(t, err)
	return buildLedgerFixture{local, db, artifacts, task, claim, run, spec}
}

func (f buildLedgerFixture) stop(t *testing.T) BuildCandidate {
	t.Helper()
	spec := resourceFixtureSpec()
	spec.CommonDir, spec.Commit = f.spec.Repository.CommonDir, f.spec.Source
	bundle, err := f.local.BeginRunResources(f.task.ProjectID, f.run.ID, spec)
	require(t, err)
	bundle, err = f.local.AdvanceRunResources(f.task.ProjectID, f.run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, grant, err := f.local.RecordHarnessLaunch(f.task.ProjectID, f.run.ID, f.run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	exit := 0
	run, err := f.local.GetRun(f.task.ProjectID, f.run.ID)
	require(t, err)
	_, err = f.local.FinishHarnessExecution(grant, HarnessCompletion{Outcome: HarnessSucceeded,
		Result: &harness.Result{Status: harness.ResultSuccess}, ExitCode: &exit,
		Observations: []harness.EventKind{harness.EventResult},
		Stdout:       HarnessOutput{Unavailable: true}, Stderr: HarnessOutput{Unavailable: true}})
	require(t, err)
	artifact, err := f.artifacts.WriteBuildEvidence(run, []byte("verified report bytes"))
	require(t, err)
	again, err := f.artifacts.WriteBuildEvidence(run, []byte("verified report bytes"))
	require(t, err)
	assertEqual(t, again, artifact)
	_, err = f.artifacts.WriteBuildEvidence(run, []byte("different report bytes"))
	assertError(t, err, store.ErrCorrupt)
	return BuildCandidate{Head: strings.Repeat("d", 40), Tree: strings.Repeat("a", 40),
		Report: InboxArtifactRef{ID: artifact.ID, Version: 1}}
}

func TestManagedBuildPublicationFencesAreOneShot(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, id := f.task.ProjectID, f.run.ID
	replay, err := f.local.BindBuild(f.claim, f.spec)
	require(t, err)
	assertEqual(t, replay, f.run)
	changed := f.spec
	changed.Route.Model = "different"
	_, err = f.local.BindBuild(f.claim, changed)
	assertError(t, err, ErrConflict)
	_, err = f.local.BindRun(owner, f.claim.ID, f.claim.Revision)
	assertError(t, err, ErrConflict)

	assertError(t, f.local.FenceBuildPush(owner, id, BuildCandidate{}), ErrConflict)
	candidate := f.stop(t)
	for _, bad := range []BuildCandidate{
		{Head: candidate.Head, Tree: candidate.Tree, Report: InboxArtifactRef{ID: candidate.Report.ID, Version: 2}},
		{Head: f.spec.Source, Tree: candidate.Tree, Report: candidate.Report},
		{Head: candidate.Head, Tree: "not a tree", Report: candidate.Report},
	} {
		if err := f.local.FenceBuildPush(owner, id, bad); err == nil {
			t.Fatalf("invalid candidate took the push fence: %+v", bad)
		}
	}
	assertError(t, f.local.FenceBuildDraft(owner, id), ErrConflict)
	raceFence := func(call func() error) {
		t.Helper()
		var group sync.WaitGroup
		results := make(chan error, 2)
		for range 2 {
			group.Go(func() { results <- call() })
		}
		group.Wait()
		close(results)
		grants := 0
		for err := range results {
			if err == nil {
				grants++
			} else if !errors.Is(err, ErrConflict) && !errors.Is(err, store.ErrConflict) {
				t.Fatalf("unexpected concurrent error: %v", err)
			}
		}
		if grants != 1 {
			t.Fatalf("expected one fenced authorization, saw %d", grants)
		}
	}
	raceFence(func() error { return f.local.FenceBuildPush(owner, id, candidate) })
	raceFence(func() error { return f.local.FenceBuildDraft(owner, id) })
	assertError(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildReady}), ErrConflict)
	assertError(t, f.local.FinishBuild(owner, id, BuildResult{}), ErrInvalid)

	row, err := f.local.GetBuild(owner, id)
	require(t, err)
	outcome := BuildResult{Outcome: BuildFailed, Evidence: []InboxArtifactRef{candidate.Report},
		BranchHead: candidate.Head, BranchObserved: true, Message: "Publication needs human reconciliation.",
		Publication: publication.Result{ID: string(id), Status: publication.Uncertain,
			Receipt: scm.PublicationReceipt{Pull: scm.PullRequest{Repository: f.spec.SCM.Repository, Number: 17}, PullID: 180}}}
	for range 2 {
		require(t, f.local.FinishBuild(owner, id, outcome))
	}
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, task.Status, StatusFailed)
	run, err := f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, run.Candidate, candidate)
	assertEqual(t, run.Publication, outcome.Publication)
	assertEqual(t, run.Branch, row.Branch)
	inbox, err := f.local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	if len(inbox.Items) != 1 || !strings.Contains(inbox.Items[0].Message, "GitHub PR #17") {
		t.Fatalf("outcome lost remote identity or duplicated notice: %+v", inbox)
	}
	task, _, err = f.local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{
		Action: Repair, Plan: task.Plan, Actor: "Human"})
	require(t, err)
	_, err = f.local.BuildPrior(task, f.spec.SCM)
	assertError(t, err, ErrConflict)
}

func TestBuildDraftDispatchRollsBackBothFences(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, id := f.task.ProjectID, f.run.ID
	require(t, f.local.FenceBuildPush(owner, id, f.stop(t)))
	const journal = "fixture-draft-journal"
	key := string(id)
	require(t, f.db.Write([]store.Change{{Namespace: journal, Key: key, Value: []byte("prepared")}},
		[]store.NewEvent{{Namespace: journal}}))
	events := []store.NewEvent{{Namespace: journal}}
	before, err := f.db.Events(0, 100)
	require(t, err)
	condition := store.Condition{Namespace: journal, Key: key, Expected: []byte("prepared")}
	change := store.Change{Namespace: journal, Key: key, Value: []byte("dispatch authorized")}
	stale := condition
	stale.Expected = []byte("stale")
	assertError(t, f.local.CommitBuildDraftDispatch(owner, id, []store.Condition{stale},
		[]store.Change{change}, events), store.ErrConflict)
	assertError(t, f.local.CommitBuildDraftDispatch(owner, id, []store.Condition{condition},
		[]store.Change{change, {Namespace: journal}}, events), store.ErrInvalid)
	row, err := f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, row.DraftFenced, false)
	persisted, err := f.db.Get(journal, key)
	require(t, err)
	assertEqual(t, string(persisted), "prepared")
	after, err := f.db.Events(0, 100)
	require(t, err)
	assertEqual(t, len(after), len(before))

	require(t, f.local.CommitBuildDraftDispatch(owner, id, []store.Condition{condition},
		[]store.Change{change}, events))
	row, err = f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, row.DraftFenced, true)
	persisted, err = f.db.Get(journal, key)
	require(t, err)
	assertEqual(t, string(persisted), "dispatch authorized")
}

func TestManagedBuildLedgerRejectsDamagedBindings(t *testing.T) {
	for _, target := range []string{"scope", "task", "invalid state", "branch", "prior", "tree", "post fence", "journal", "remote head", "current pull", "latest pointer", "absent primary"} {
		t.Run(target, func(t *testing.T) {
			f := newBuildLedgerFixture(t)
			owner, id := f.task.ProjectID, f.run.ID
			row, err := f.local.GetBuild(owner, id)
			require(t, err)
			switch target {
			case "scope":
				row.ProjectID = projectID(400)
				row.Repository.ProjectID = row.ProjectID
			case "task":
				row.TaskID = taskID(400)
			case "invalid state":
				row.Outcome = "unrecognized"
			case "branch":
				row.Branch = "contributor/branch"
			case "prior":
				row.Prior = BuildPull{Number: 7, ID: 8, Branch: "different", Head: f.spec.Source}
			case "tree":
				row.Candidate = BuildCandidate{Head: strings.Repeat("a", 40), Tree: "short"}
			case "post fence":
				row.DraftFenced = true
			case "journal":
				row.Publication.ID = "another run"
			case "remote head":
				row.BranchHead = f.spec.Source
			case "current pull":
				row.CurrentPull = BuildPull{Number: 7, ID: 8, Branch: row.Branch, Head: f.spec.Source}
			case "latest pointer":
				investigationWriteFault(t, f.db, buildLatestNamespace, buildIndexKey(owner, f.task.ID), "misbound")
				_, err := f.local.BuildPrior(f.task, f.spec.SCM)
				assertError(t, err, store.ErrCorrupt)
				return
			case "absent primary":
				investigationWriteFault(t, f.db, buildNamespace, string(id), nil)
				_, err := f.local.GetRun(owner, id)
				assertError(t, err, store.ErrCorrupt)
				return
			}
			investigationWriteFault(t, f.db, buildNamespace, string(id), row)
			_, err = f.local.GetRun(owner, id)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestBuildReleaseSupersededBeforeRemoteFence(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, id := f.task.ProjectID, f.run.ID
	candidate := f.stop(t)
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	_, err = f.artifacts.AppendArtifact(owner, task.ID, task.Plan.ArtifactID,
		ArtifactDraft{Title: "New plan", Provenance: Provenance{Source: SourceHuman, Author: "Planner"}}, strings.NewReader("New bytes"))
	require(t, err)
	assertError(t, f.local.FenceBuildPush(owner, id, candidate), ErrConflict)
	require(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildFailed, Message: "Fixture withdrawal"}))
	row, err := f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, row.Outcome, BuildSuperseded)
	assertEqual(t, row.Candidate, BuildCandidate{})
	task.Revision = math.MaxUint64
	_, _, err = f.local.buildTaskWrite(task, []WorkflowStep{ReportBuildFailure}, task.PR)
	assertError(t, err, ErrConflict)
}

func TestManagedBuildStorageFaultsDoNotConsumeAuthority(t *testing.T) {
	for _, scenario := range []string{"wrong project", "missing run", "missing evidence", "unreadable evidence", "wrong source", "wrong adapter", "invalid launch clock", "invalid transition clock", "invalid release clock", "unencodable release clock", "invalid inbox clock", "corrupt graph", "conflicting prior"} {
		t.Run(scenario, func(t *testing.T) {
			f := newBuildLedgerFixture(t)
			owner, id := f.task.ProjectID, f.run.ID
			missing := RunID("run_" + strings.Repeat("0", 32))
			future := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			faultClock := func(at time.Time) *Local { return NewLocal(f.db, func() time.Time { return at }) }
			switch scenario {
			case "wrong project":
				_, err := f.local.GetBuild(projectID(900), id)
				assertError(t, err, store.ErrCorrupt)
			case "missing run":
				assertError(t, f.local.FenceBuildPush(owner, missing, BuildCandidate{}), ErrNotFound)
			case "missing evidence":
				assertError(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildFailed,
					Evidence: []InboxArtifactRef{{ID: ArtifactID(strings.Repeat("e", 32)), Version: 1}}}), ErrConflict)
			case "unreadable evidence":
				candidate := f.stop(t)
				record, err := f.artifacts.getVersion(owner, f.task.ID, candidate.Report.ID, 1)
				require(t, err)
				require(t, os.Remove(filepath.Join(f.artifacts.dataDir, artifactsDirectory, record.blobName())))
				run, err := f.local.GetRun(owner, id)
				require(t, err)
				_, err = f.artifacts.WriteBuildEvidence(run, []byte("verified report bytes"))
				if err == nil {
					t.Fatal("replay accepted missing evidence bytes")
				}
				assertError(t, f.local.CheckRunResourceRemoval(owner, id), ErrConflict)
			case "wrong source", "wrong adapter", "invalid launch clock":
				spec := resourceFixtureSpec()
				spec.CommonDir, spec.Commit = f.spec.Repository.CommonDir, f.spec.Source
				if scenario == "wrong source" {
					spec.Commit = strings.Repeat("0", 40)
				}
				bundle, err := f.local.BeginRunResources(owner, id, spec)
				require(t, err)
				bundle, err = f.local.AdvanceRunResources(owner, id, bundle.Revision, ResourcesReady, resourceFixtureProof())
				require(t, err)
				adapter, local := "codex", f.local
				if scenario == "wrong adapter" {
					adapter = "claude"
				}
				if scenario == "invalid launch clock" {
					local = faultClock(future)
				}
				_, _, err = local.RecordHarnessLaunch(owner, id, f.run.Revision, bundle.Revision, adapter, nil)
				if err == nil {
					t.Fatal("invalid launch obtained permission")
				}
				run, err := f.local.GetRun(owner, id)
				require(t, err)
				assertEqual(t, run.State, RunPrepared)
			case "invalid transition clock":
				err := faultClock(future).FinishBuild(owner, id, BuildResult{Outcome: BuildFailed, Message: "Fixture"})
				if err == nil {
					t.Fatal("invalid audit time consumed release")
				}
			case "invalid release clock":
				assertError(t, faultClock(time.Time{}).FinishBuild(owner, id, BuildResult{Outcome: BuildDeferred}), ErrInvalid)
			case "unencodable release clock":
				assertError(t, faultClock(future).FinishBuild(owner, id, BuildResult{Outcome: BuildDeferred}), ErrInvalid)
			case "invalid inbox clock":
				_ = f.stop(t)
				assertError(t, faultClock(time.Time{}).FinishBuild(owner, id, BuildResult{Outcome: BuildFailed, Message: "Fixture"}), ErrInvalid)
			case "corrupt graph":
				_ = f.stop(t)
				investigationWriteFault(t, f.db, relationshipNamespace, string(owner), "invalid graph")
				assertError(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildFailed, Message: "Fixture"}), store.ErrCorrupt)
			case "conflicting prior":
				spec := f.spec
				spec.Prior = BuildPull{Number: 5, ID: 7, Branch: "shipit/previous", Head: f.spec.Source}
				err := f.db.ReadRecords(func(view store.RecordView) error {
					_, _, err := bindBuild(&eligibilityRecords{view: view}, f.run, f.task, spec)
					return err
				})
				assertError(t, err, ErrConflict)
			}
		})
	}
}

func TestBuildRetainsOwnedPriorAfterPreparationFailure(t *testing.T) {
	f := newBuildLedgerFixture(t)
	row, err := f.local.GetBuild(f.task.ProjectID, f.run.ID)
	require(t, err)
	row.Prior = BuildPull{Number: 7, ID: 71, Branch: "shipit/earlier", Head: f.spec.Source}
	row.Branch, row.Outcome = row.Prior.Branch, BuildFailed
	investigationWriteFault(t, f.db, buildNamespace, string(row.RunID), row)
	task := f.task
	task.PR = row.Prior.Revision(row.SCM.Repository)
	task.PR.Revision = strings.Repeat("a", 40)
	pull, err := f.local.BuildPrior(task, row.SCM)
	require(t, err)
	if pull.Head != task.PR.Revision || pull.Branch != row.Prior.Branch || pull.ID != row.Prior.ID {
		t.Fatalf("latest failed preparation lost owned branch or exact repair head: %+v", pull)
	}
}

func TestBuildEvidenceReplayRejectsCorruptVersionMetadata(t *testing.T) {
	f := newBuildLedgerFixture(t)
	candidate := f.stop(t)
	run, err := f.local.GetRun(f.task.ProjectID, f.run.ID)
	require(t, err)
	investigationWriteFault(t, f.db, artifactVersionNamespace(f.task.ProjectID, f.task.ID, candidate.Report.ID), versionKey(1), "damaged metadata")
	_, err = f.artifacts.WriteBuildEvidence(run, []byte("verified report bytes"))
	assertError(t, err, store.ErrCorrupt)
}

func TestBuildEvidenceRefRejectsOtherProvenance(t *testing.T) {
	f := newBuildLedgerFixture(t)
	run, err := f.local.GetRun(f.task.ProjectID, f.run.ID)
	require(t, err)
	_, err = f.artifacts.createArtifact(run.ProjectID, run.TaskID, ArtifactID(run.ClaimID),
		ArtifactDraft{Title: buildEvidenceTitle, Provenance: Provenance{Source: SourceHuman, Author: "Reviewer"}},
		strings.NewReader("different artifact"))
	require(t, err)
	ref, err := f.artifacts.BuildEvidenceRef(t.Context(), run)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, ref, InboxArtifactRef{})
}
