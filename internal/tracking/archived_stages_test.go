package tracking

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestArchivedInvestigationHandoffSurvivesFlowMove(t *testing.T) {
	db := openRetiredDatabase(t, "legacy-investigation.db.gz")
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
		replaceEligibilityRow(t, db, investigationNamespace, string(handoff.ID), fixtureJSON(t, bad))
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
	replaceEligibilityRow(t, db, runNamespace(owner), string(failed.ID), fixtureJSON(t, runRecord{Kind: forged.State, Run: forged}))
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
	replaceEligibilityRow(t, db, taskNamespace(owner), string(task.ID), fixtureJSON(t, task))
	replaceDecisionRow(t, db, decision)
	got, err := l.GetTaskDecision(owner, task.ID, 1)
	require(t, err)
	assertEqual(t, got, decision)
	assertEqual(t, got.Commits.List(), []string{"deadcafe", "0123456"})
	assertEqual(t, string(fixtureJSON(t, CommitRefs{})), "[]")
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
	task.Revision++
	task.DecisionVersion = 2
	replaceEligibilityRow(t, f.db, taskNamespace(owner), string(id), fixtureJSON(t, task))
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
	replaceEligibilityRow(t, f.db, taskNamespace(owner), string(id), fixtureJSON(t, task))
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

// The decision has the whole subject it reviewed, so it reads without the
// record of the baseline it names.
func TestArchivedQARetryValidatesReviewedSubject(t *testing.T) {
	db := openRetiredDatabase(t, "legacy-qa-retry.db.gz")
	l, owner, reading := readRetired(t, db)
	var decision HumanDecision
	for _, task := range reading.Tasks {
		for _, item := range task.Decisions {
			if item.QABaseRecovery != nil {
				decision = item
			}
		}
	}
	assertEqual(t, decision.Action, RetryQA)
	assertEqual(t, decision.QABaseRecovery.Previous.Head.SHA, decision.PR.Revision)
	for name, mutate := range map[string]func(*HumanDecision){
		"another action":        func(d *HumanDecision) { d.Action = Stop },
		"no prior review":       func(d *HumanDecision) { d.ReviewedRevision = 2 },
		"no baseline run":       func(d *HumanDecision) { d.QABaseRecovery.Baseline.Run = "" },
		"no baseline report":    func(d *HumanDecision) { d.QABaseRecovery.Baseline.Report.ID = "" },
		"another reviewed head": func(d *HumanDecision) { d.QABaseRecovery.Previous.Head.SHA = strings.Repeat("e", 40) },
		"changed head":          func(d *HumanDecision) { d.QABaseRecovery.Current.Head.Branch = "another" },
		"unchanged base":        func(d *HumanDecision) { d.QABaseRecovery.Current.Base = d.QABaseRecovery.Previous.Base },
		"invalid previous base": func(d *HumanDecision) { d.QABaseRecovery.Previous.Base.SHA = "\x1b[31m" },
		"invalid current base":  func(d *HumanDecision) { d.QABaseRecovery.Current.Base.SHA = "\x1b[31m" },
	} {
		t.Run(name, func(t *testing.T) {
			bad, recovery := decision, *decision.QABaseRecovery
			bad.QABaseRecovery = &recovery
			mutate(&bad)
			assertEqual(t, bad.Valid(), false)
			replaceDecisionRow(t, db, bad)
			_, err := l.GetTaskDecision(owner, bad.TaskID, bad.Version)
			assertError(t, err, store.ErrCorrupt)
		})
	}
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
