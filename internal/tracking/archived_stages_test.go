package tracking

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"strings"

	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

//go:embed testdata/legacy-build.db.gz
var legacyBuildDB []byte

//go:embed testdata/legacy-investigation.db.gz
var legacyInvestigationDB []byte

func TestArchivedBuildRunRetainsPublicationMetadata(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyBuildDB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	page, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 1)
	run := page.Items[0]
	assertEqual(t, run.Build, true)
	row, err := readBuild(db, owner, run.ID)
	require(t, err)
	assertEqual(t, row.Outcome, BuildReady)
	assertEqual(t, row.Publication.Status, "confirmed")
	stored, err := db.Get(buildNamespace, string(run.ID))
	require(t, err)
	var record struct{ Publication json.RawMessage }
	require(t, json.Unmarshal(stored, &record))
	assertEqual(t, string(tadRaw(t, row.Publication)), string(record.Publication))
	task, err := l.GetTask(owner, run.TaskID)
	require(t, err)
	assertEqual(t, row.CurrentPull.Revision(row.SCM.Repository), task.PR)
	assertEqual(t, run.PR, PRRevision{})
	process, err := l.GetHarnessExecution(owner, run.ID)
	require(t, err)
	assertEqual(t, process.CapacityReleased, true)

	for name, mutate := range map[string]func(*Build){
		"valid prior linked retry": func(b *Build) {
			b.Prior, b.DraftFenced, b.Publication, b.PublicationRecordedAt = b.CurrentPull, false, scm.PublicationResult{}, time.Time{}
		},
		"valid archived failure": func(b *Build) { b.Outcome = BuildFailed; b.CurrentPull = BuildPull{} },
		"wrong project": func(b *Build) {
			b.Repository.CommonDir = "/synthetic/another/.git"
			sum := sha256.Sum256([]byte(b.Repository.CommonDir))
			b.ProjectID = project.ID(hex.EncodeToString(sum[:]))
			b.Repository.ProjectID = b.ProjectID
		},
		"wrong task":                    func(b *Build) { b.TaskID = taskID(99) },
		"wrong adapter":                 func(b *Build) { b.Route.Harness = config.ClaudeCode },
		"invalid base":                  func(b *Build) { b.BaseSHA = "invalid" },
		"invalid new branch":            func(b *Build) { b.Branch = "another" },
		"invalid prior":                 func(b *Build) { b.Prior = BuildPull{Number: 9} },
		"invalid candidate":             func(b *Build) { b.Candidate.Tree = "invalid" },
		"invalid push fence":            func(b *Build) { b.Candidate = BuildCandidate{} },
		"invalid dispatch":              func(b *Build) { b.Publication.ID = "wrong" },
		"invalid publication timestamp": func(b *Build) { b.Publication = scm.PublicationResult{} },
		"unobserved branch":             func(b *Build) { b.BranchObserved = false },
		"wrong current PR head":         func(b *Build) { b.CurrentPull.Head = b.BaseSHA },
		"ready without a PR":            func(b *Build) { b.CurrentPull = BuildPull{} },
		"unknown state":                 func(b *Build) { b.Outcome = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := row
			mutate(&changed)
			replaceEligibilityRow(t, db, buildNamespace, string(run.ID), tadRaw(t, changed))
			got, err := l.GetRun(owner, run.ID)
			if name == "valid prior linked retry" || name == "valid archived failure" {
				require(t, err)
				assertEqual(t, got, run)
			} else {
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, got, Run{})
			}
		})
	}
}

func TestArchivedInvestigationHandoffSurvivesFlowMove(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyInvestigationDB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	page, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 2)
	var handoff, failed Run
	for _, run := range page.Items {
		row, err := readInvestigation(db, owner, run.ID)
		require(t, err)
		switch row.Outcome {
		case InvestigationHandoff:
			handoff = run
		case InvestigationFailed:
			failed = run
		}
	}
	task, err := l.GetTask(owner, handoff.TaskID)
	require(t, err)
	target, bundle, err := l.FindNativeTarget(owner, handoff.TaskID, handoff.ID)
	require(t, err)
	assertEqual(t, target.RunID, handoff.ID)
	assertEqual(t, bundle.State, ResourcesReady)
	_, err = l.UpdateCard(FlowView{ProjectID: owner, Definition: flow.Default()}, task.ID, task.Revision,
		CardUpdate{Phase: PhaseTAD, Status: StatusComplete, Actor: "fixture"}, false)
	require(t, err)
	after, _, err := l.FindNativeTarget(owner, handoff.TaskID, handoff.ID)
	require(t, err)
	assertEqual(t, after, target)
	decisions, err := l.ListTaskDecisions(owner, failed.TaskID, PageRequest{})
	require(t, err)
	assertEqual(t, len(decisions.Items), 3)
	assertEqual(t, decisions.Items[0].InvestigationFailure, failed.ID)
	assertEqual(t, decisions.Items[2].PriorInvestigationRetry, failed.ID)
	_, err = readInvestigation(db, projectID(99), handoff.ID)
	assertError(t, err, store.ErrCorrupt)
	handoffRow, err := readInvestigation(db, owner, handoff.ID)
	require(t, err)
	for _, fault := range []string{"wrong adapter", "unrecorded transition", "unknown outcome"} {
		bad := handoffRow
		switch fault {
		case "wrong adapter":
			bad.Route.Harness = config.ClaudeCode
		case "unrecorded transition":
			bad.Outcome = ""
		case "unknown outcome":
			bad.Outcome = "unknown"
		}
		replaceEligibilityRow(t, db, investigationNamespace, string(handoff.ID), tadRaw(t, bad))
		_, err := l.GetRun(owner, handoff.ID)
		assertError(t, err, store.ErrCorrupt)
	}
	raw, err := db.Get(investigationNamespace, string(failed.ID))
	require(t, err)
	replaceEligibilityRow(t, db, investigationNamespace, string(failed.ID), nil)
	_, err = l.GetRun(owner, failed.ID)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetTaskDecision(owner, failed.TaskID, 1)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.GetTaskDecision(owner, failed.TaskID, 3)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, investigationNamespace, string(failed.ID), raw)
	namespace := decisionNamespace(owner, failed.TaskID)
	replaceEligibilityRow(t, db, namespace, versionKey(1), nil)
	_, err = l.GetTaskDecision(owner, failed.TaskID, 3)
	assertError(t, err, store.ErrCorrupt)
	replaceDecisionRow(t, db, decisions.Items[0])
	// A forged launch cannot shorten the revision interval of a failed run.
	forged := failed
	forged.State, forged.Revision, forged.LaunchIntentAt = RunLaunchIntended, 2, fixtureTime
	replaceEligibilityRow(t, db, runNamespace(owner), string(failed.ID), tadRaw(t, runRecord{Kind: forged.State, Run: forged}))
	_, err = l.GetTaskDecision(owner, failed.TaskID, 1)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, runNamespace(owner), string(failed.ID), nil)
	_, err = l.GetTaskDecision(owner, failed.TaskID, 1)
	assertError(t, err, store.ErrCorrupt)
}

func TestArchivedCompletionAttestationReadsExactCommits(t *testing.T) {
	l, db, _, owner, task := workflowFixture(t)
	before := task
	task.Revision++
	task.Phase, task.Status, task.DecisionVersion = PhaseShip, StatusComplete, 1
	decision := HumanDecision{TaskID: task.ID, ProjectID: owner, Version: 1, ReviewedRevision: before.Revision,
		Action: Complete, Actor: "fixture", RecordedAt: fixtureTime, Note: "Completed directly.", Commits: CommitRefs{"deadcafe", "0123456"}}
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), tadRaw(t, task))
	replaceDecisionRow(t, db, decision)
	got, err := l.GetTaskDecision(owner, task.ID, 1)
	require(t, err)
	assertEqual(t, got, decision)
	assertEqual(t, got.Commits.List(), []string{"deadcafe", "0123456"})
	assertEqual(t, string(tadRaw(t, CommitRefs{})), "[]")
	for _, refs := range []CommitRefs{{"short"}, {"UPPERCA"}, {"deadbeef", "deadbeef"}} {
		bad := decision
		bad.Commits = refs
		replaceDecisionRow(t, db, bad)
		_, err := l.GetTaskDecision(owner, task.ID, 1)
		assertError(t, err, store.ErrCorrupt)
	}
	damaged := decision
	damaged.Commits = CommitRefs{"", "deadbeef"}
	assertEqual(t, damaged.Valid(), false)
	replaceDecisionRow(t, db, HumanDecision{TaskID: task.ID, ProjectID: owner, Version: 1, ReviewedRevision: before.Revision,
		Action: Complete, Actor: "fixture", RecordedAt: fixtureTime})
	_, err = l.GetTaskDecision(owner, task.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	for _, raw := range []string{"null", "{}", "[]", `[""]`, `["a","b","c","d","e","f","g","h","i"]`} {
		var refs CommitRefs
		if err := json.Unmarshal([]byte(raw), &refs); err == nil {
			t.Fatalf("accepted malformed archived commit references %s", raw)
		}
	}
}

func TestArchivedDecisionRejectsAlteredCarriedHandoff(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	input := f.Decisions.Items[0]
	task := f.Task
	task.Delivery = DeliveryOutcome{}
	task.Revision++
	task.DecisionVersion = 2
	replaceEligibilityRow(t, f.db, taskNamespace(owner), string(id), tadRaw(t, task))
	next := input
	next.Version, next.ReviewedRevision, next.Action, next.PR = 2, task.Revision-1, Repair, task.PR
	replaceDecisionRow(t, f.db, next)
	got, err := f.local.GetTaskDecision(owner, id, 2)
	require(t, err)
	assertEqual(t, got, next)
	altered := *next.Handoff
	altered.SourceCommit = strings.Repeat("f", 40)
	next.Handoff = &altered
	replaceDecisionRow(t, f.db, next)
	_, err = f.local.GetTaskDecision(owner, id, 2)
	assertError(t, err, store.ErrCorrupt)

	// A structurally valid review cannot point to a different pull request.
	next.PR.Identity = "archive#99"
	replaceDecisionRow(t, f.db, next)
	_, err = f.local.GetTaskDecision(owner, id, 2)
	assertError(t, err, store.ErrCorrupt)

	repo, err := f.db.Get(projectRepositoryNamespace, string(owner))
	require(t, err)
	replaceEligibilityRow(t, f.db, projectRepositoryNamespace, string(owner), nil)
	_, err = f.local.GetTaskDecision(owner, id, 1)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, f.db, projectRepositoryNamespace, string(owner), repo)

	parent := createTask(t, f.local, owner)
	artifacts, err := OpenArtifacts(f.local, t.TempDir())
	require(t, err)
	shared := planArtifact(t, artifacts, parent)
	task.Split = SplitOrigin{ParentID: parent.ID, ParentRevision: parent.Revision, SharedPlan: shared, Title: task.Title, Actor: "archived"}
	task.DecisionVersion = 1
	replaceEligibilityRow(t, f.db, taskNamespace(owner), string(id), tadRaw(t, task))
	replaceEligibilityRow(t, f.db, splitNamespace(owner), string(id), splitPublication(task))
	input.SplitChild = true
	replaceDecisionRow(t, f.db, input)
	got, err = f.local.GetTaskDecision(owner, id, 1)
	require(t, err)
	assertEqual(t, got, input)
	replaceEligibilityRow(t, f.db, artifactVersionNamespace(owner, parent.ID, shared.ArtifactID), versionKey(shared.Version), nil)
	_, err = f.local.GetTaskDecision(owner, id, 1)
	assertError(t, err, store.ErrCorrupt)

	for _, bad := range []HumanDecision{
		{Action: "unknown"},
		{Action: Release, InvestigationFailure: RunID("run_" + strings.Repeat("f", 32))},
		{Action: Stop, Handoff: input.Handoff},
		{Action: Release, QABaseRecovery: &QABaseRecovery{}},
	} {
		bad.ProjectID, bad.TaskID, bad.Version, bad.ReviewedRevision, bad.Actor, bad.RecordedAt = owner, id, 1, 4, "fixture", fixtureTime
		assertEqual(t, bad.Valid(), false)
	}
}

func TestArchivedQARetryValidatesExactBaseline(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyQADB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	runs, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	var run Run
	for _, row := range runs.Items {
		if row.QABaseline {
			run = row
		}
	}
	baseline, err := readQABaseline(db, owner, run.ID)
	require(t, err)
	task, err := l.GetTask(owner, baseline.TaskID)
	require(t, err)
	task.Revision++
	task.DecisionVersion++
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), tadRaw(t, task))
	previous := baseline.Subject
	current := previous
	current.Base.SHA = strings.Repeat("f", 40)
	decision := HumanDecision{TaskID: task.ID, ProjectID: owner, Action: RetryQA, Actor: "fixture", Version: task.DecisionVersion,
		PR: task.PR, ReviewedRevision: task.Revision - 1, RecordedAt: fixtureTime,
		QABaseRecovery: &QABaseRecovery{Baseline: baseline.stageRef(), Previous: previous, Current: current}}
	replaceDecisionRow(t, db, decision)
	got, err := l.GetTaskDecision(owner, task.ID, decision.Version)
	require(t, err)
	assertEqual(t, got, decision)
	replaceEligibilityRow(t, db, qaBaselineNamespace, string(run.ID), nil)
	_, err = l.GetTaskDecision(owner, task.ID, decision.Version)
	assertError(t, err, store.ErrCorrupt)
}

func TestArchivedHandoffCanonicalPrerequisites(t *testing.T) {
	f := openLegacyHistory(t)
	d := f.Decisions.Items[0]
	a := *d.Handoff
	a.PrerequisiteIDs = []TaskID{taskID(81), taskID(82)}
	relations := TaskRelationships{ParentID: a.ParentID, DependencyIDs: a.PrerequisiteIDs}
	a.GraphRevision = relations.ReviewRevision(d.ProjectID, d.TaskID, a.GraphGeneration)
	assertEqual(t, a.valid(d.ProjectID, d.TaskID), true)
	bad := a
	bad.PrerequisiteIDs = []TaskID{taskID(82), taskID(81)}
	assertEqual(t, bad.valid(d.ProjectID, d.TaskID), false)
	bad = a
	bad.SourceCommit = "malformed"
	assertEqual(t, bad.valid(d.ProjectID, d.TaskID), false)
	next := d
	next.ReviewedRevision++
	assertEqual(t, next.ReachableAfter(d), true)
}

func TestArchivedStopCanBeReadBeforeAnyNewMove(t *testing.T) {
	l, db, _, owner, task := workflowFixture(t)
	_, record, err := seedDecision(t, l, task, Stop, PlanVersion{}, "fixture")
	require(t, err)
	got, err := l.GetTaskDecision(owner, task.ID, record.Version)
	require(t, err)
	assertEqual(t, got, record)
	record.PR = PRRevision{Identity: "missing-pull", Revision: "later"}
	replaceDecisionRow(t, db, record)
	_, err = l.GetTaskDecision(owner, task.ID, record.Version)
	assertError(t, err, store.ErrCorrupt)
}
