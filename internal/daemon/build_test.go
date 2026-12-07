package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const testBuildToken = "fixture-build-known-value-417"

type daemonBuildFixture struct {
	*resourceFixture
	worker builder
	task   tracking.Task
	spec   tracking.BuildSpec
	cfg    config.Config
	remote string
}

func makeDaemonBuildFixture(t *testing.T) daemonBuildFixture {
	t.Helper()
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	repository, err := f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Build payload", OriginalReport: "Original approved scope"})
	resourceOK(t, err)
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task, err = f.local.TransitionTask(f.owner, task.ID, task.Revision, step, task.PR)
		resourceOK(t, err)
	}
	content, err := runner.artifacts.CreateArtifact(f.owner, task.ID, tracking.ArtifactDraft{
		Title: "Plan", Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Reviewer"},
	}, strings.NewReader("Reviewed plan bytes"))
	resourceOK(t, err)
	graph, generation, err := f.local.GetReviewedTaskRelationships(f.owner, task.ID)
	resourceOK(t, err)
	graphVersion := graph.ReviewRevision(f.owner, task.ID, generation)
	task, _, err = f.local.RecordHumanDecisionWithSource(f.owner, task.ID, task.Revision, tracking.DecisionInput{
		Action: tracking.Release, Actor: "Reviewer", Plan: tracking.PlanVersion{ArtifactID: content.ID, Version: 1},
		Review: tracking.ReleaseReview{SourceCommit: f.commit, GraphRevision: graphVersion},
	}, repository)
	resourceOK(t, err)
	remote := filepath.Join(t.TempDir(), "remote")
	fixtureGit(t, f.repo, "init", "--bare", "--template=", remote)
	fixtureGit(t, f.repo, "push", remote, f.commit+":refs/heads/main")
	configFile := filepath.Join(f.data, "config-build.json")
	const env = "SHIPIT_BUILD_TOKEN_FIXTURE"
	t.Setenv(env, testBuildToken)
	binding := config.BuildSCM{Repository: scm.Repository{Owner: "fixture", Name: "build", ID: 24},
		AuthorID: 71, BaseBranch: "main", TokenEnv: env}
	bindingJSON, err := json.Marshal(binding)
	resourceOK(t, err)
	settings := fmt.Sprintf(`{"version":1,"roles":{"build":{"harness":"codex","model":"test-model"}},"projects":{%q:{"build_scm":%s}}}`, f.owner, bindingJSON)
	resourceOK(t, os.WriteFile(configFile, []byte(settings), 0600))
	cfg, err := config.Load(configFile)
	resourceOK(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testBuildToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":71}`)
		case "/repos/fixture/build":
			fmt.Fprint(w, `{"id":24,"full_name":"fixture/build"}`)
		case "/repos/fixture/build/git/ref/heads/main":
			fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, f.commit)
		default:
			t.Errorf("unexpected Build SCM request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	worker := builder{runner: runner, db: f.db, cfg: Config{ConfigFile: configFile,
		BuildTransport: BuildTransport{API: server.URL, BareRepository: remote}}}
	spec := tracking.BuildSpec{Route: config.Route{Harness: config.Codex, Model: "test-model"},
		Repository: repository, Source: f.commit, GraphRevision: graphVersion, SCM: binding, BaseSHA: f.commit}
	return daemonBuildFixture{f, worker, task, spec, cfg, remote}
}

func (f daemonBuildFixture) bind(t *testing.T) tracking.Run {
	t.Helper()
	claim, err := f.local.Reservations(f.cfg).Reserve(f.owner, f.task.ID, f.task.Revision)
	resourceOK(t, err)
	run, err := f.local.BindBuild(claim, f.spec)
	resourceOK(t, err)
	return run
}

func daemonBuildReport(source string) string {
	return fmt.Sprintf(`{"status":"success","workspace_head":%q,"paths":["payload"],"summary":"Change payload","checks":[{"command":"cat payload","exit_code":0}],"gaps":[],"title":"Build title","body":"Reviewed Build"}`, source)
}

func TestBuildFailedResultsPreserveOwnedEvidence(t *testing.T) {
	for _, scenario := range []string{"preparation", "reported failure", "malformed", "unexpected file", "literal credential", "decoded credential", "staged change", "head moved", "stop while running"} {
		t.Run(scenario, func(t *testing.T) {
			f := makeDaemonBuildFixture(t)
			ctx := t.Context()
			run := f.bind(t)
			report := daemonBuildReport(f.commit)
			script := `/bin/cat >/dev/null
test "$1" = exec
test "$4" = --sandbox=workspace-write
test "$5" = --model=test-model
printf 'updated payload\n' > payload
`
			switch scenario {
			case "preparation":
				fixtureGit(t, f.repo, "commit", "--allow-empty", "-m", "Remote changed")
				fixtureGit(t, f.repo, "push", f.remote, "HEAD:refs/heads/main")
			case "reported failure":
				report = strings.Replace(report, `"status":"success"`, `"status":"failure"`, 1)
			case "malformed":
				report = `{"approval":"pass"}`
			case "unexpected file":
				script += "printf 'uncaptured file' > unexpected\n"
			case "literal credential":
				script += "printf '%s\\n' " + codexShellLiteral(testBuildToken) + " >&2\n"
				report = strings.Replace(report, "Reviewed Build", testBuildToken, 1)
			case "decoded credential":
				report = strings.Replace(report, "Reviewed Build", `\u0066`+testBuildToken[1:], 1)
			case "staged change":
				script += "git add payload\n"
			case "head moved":
				script += "git -c user.name=Fixture -c user.email=fixture@example.test commit -am 'Unexpected local commit' >&2\n"
			}
			marker := filepath.Join(t.TempDir(), "active")
			release := filepath.Join(t.TempDir(), "release")
			script += "printf running > " + codexShellLiteral(marker) + "\n"
			if scenario == "stop while running" {
				script += "while test ! -e " + codexShellLiteral(release) + "; do /bin/sleep 0.02; done\n"
			}
			f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+script+
				"printf '%s' "+codexShellLiteral(investigationCodexOutput(report))+"\n")
			connect, err := f.worker.connectBuild(f.spec.SCM)
			resourceOK(t, err)
			invocation, err := f.worker.buildInvocation(ctx, f.spec.Route, "Synthetic approved Build", connect.token)
			resourceOK(t, err)
			offer := buildOffer{spec: f.spec, invocation: invocation, connection: connect}
			if scenario == "stop while running" {
				done := make(chan error, 1)
				go func() { done <- f.worker.execute(ctx, run, offer) }()
				waitBuildMarker(t, marker)
				running, err := f.local.GetTask(f.owner, f.task.ID)
				resourceOK(t, err)
				_, err = f.local.TransitionTask(f.owner, f.task.ID, running.Revision, tracking.ReportBuildReady,
					tracking.PRRevision{Identity: "unexpected", Revision: f.commit})
				resourceError(t, err, tracking.ErrConflict)
				_, _, err = f.local.RecordHumanDecision(f.owner, f.task.ID, running.Revision, tracking.DecisionInput{
					Action: tracking.Stop, Actor: "Operator", Plan: running.Plan})
				resourceOK(t, err)
				resourceOK(t, os.WriteFile(release, nil, 0600))
				resourceOK(t, <-done)
			} else {
				resourceOK(t, f.worker.execute(ctx, run, offer))
			}
			current, err := f.local.GetTask(f.owner, f.task.ID)
			resourceOK(t, err)
			row, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			inbox, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			resourceOK(t, err)
			if len(inbox.Items) != 1 || current.PR != (tracking.PRRevision{}) || row.Candidate != (tracking.BuildCandidate{}) ||
				row.DraftFenced || current.BuildDecisionVersion != 0 || current.Phase != tracking.PhaseBuild {
				t.Fatalf("failed Build changed its authority: task=%+v result=%+v inbox=%+v", current, row, inbox)
			}
			if scenario == "stop while running" {
				if !current.Stopped || row.Outcome != tracking.BuildSuperseded {
					t.Fatalf("stop was not preserved: %+v %+v", current, row)
				}
			} else if current.Status != tracking.StatusFailed || row.Outcome != tracking.BuildFailed {
				t.Fatalf("expected Build failure: %+v %+v", current, row)
			}
			_, err = f.local.Reservations(f.cfg).ActiveForTask(f.owner, f.task.ID)
			resourceError(t, err, tracking.ErrNotFound)
			persisted, err := f.local.GetRun(f.owner, run.ID)
			resourceOK(t, err)
			if scenario == "preparation" {
				_, err := os.Stat(marker)
				resourceError(t, err, os.ErrNotExist)
				if persisted.State != tracking.RunPrepared || !persisted.LaunchIntentAt.IsZero() {
					t.Fatalf("preparation failure fabricated process intent: %+v", persisted)
				}
				_, err = f.worker.runner.Get(f.owner, run.ID)
				resourceError(t, err, tracking.ErrNotFound)
				return
			}
			resources, err := f.resources.Get(f.owner, run.ID)
			resourceOK(t, err)
			if resources.State != tracking.ResourcesReady || len(inbox.Items[0].Artifacts) == 0 ||
				fixtureGit(t, f.remote, "for-each-ref", "--format=%(refname)") != "refs/heads/main" {
				t.Fatalf("failure lost owned resources or wrote a remote branch: %+v %+v", resources, inbox)
			}
			for _, ref := range inbox.Items[0].Artifacts {
				payload, err := f.worker.readBuildArtifact(ctx, f.task, f.task.ID,
					tracking.PlanVersion{ArtifactID: ref.ID, Version: ref.Version}, harness.MaxCaptureBytes)
				resourceOK(t, err)
				if strings.Contains(payload, testBuildToken) {
					t.Fatal("known credential was stored in Build evidence")
				}
			}
		})
	}
}

func TestBuildRecoveryRetainsUnknownProcess(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx := t.Context()
	_, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	_, _, err = f.local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, 2, "codex", nil)
	resourceOK(t, err)
	for range 2 {
		resourceOK(t, f.local.RecoverInterruptedExecutions(ctx))
		resourceOK(t, f.worker.reconcile(ctx))
	}
	inbox, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	current, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	claim, err := f.local.Reservations(f.cfg).ActiveForTask(f.owner, f.task.ID)
	resourceOK(t, err)
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceError(t, err, tracking.ErrConflict)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxInterruptedRun ||
		claim.ID != run.ClaimID || current.Status != tracking.StatusRunning {
		t.Fatalf("restart fabricated a process outcome or duplicated its notice: %+v %+v %+v", inbox, claim, current)
	}
}

func TestBuildBoundedReportAndLiteralPaths(t *testing.T) {
	commit := strings.Repeat("f", 40)
	valid := daemonBuildReport(commit)
	for _, text := range []string{
		strings.Repeat("x", maxBuildReport+1), `{"paths":null}`,
		strings.Replace(valid, commit, strings.Repeat("a", 40), 1),
		strings.Replace(valid, `["payload"]`, `["payload","payload"]`, 1),
		strings.Replace(valid, `["payload"]`, `["../outside"]`, 1),
		strings.Replace(valid, `["payload"]`, `["dir/.GiT/config"]`, 1),
		strings.Replace(valid, `["payload"]`, `[]`, 1),
		strings.Replace(valid, `"exit_code":0`, `"exit_code":1`, 1),
		strings.Replace(valid, `"gaps":[]`, `"gaps":[""]`, 1),
	} {
		_, err := parseBuildReport(text, commit)
		resourceError(t, err, errBuildEvidence)
	}
	for _, path := range []string{"space in file", ":literal", "dir/payload", "a[b]"} {
		if !validBuildPath(path) {
			t.Fatalf("rejected literal path %q", path)
		}
	}
}

func TestBuildDaemonPrerequisitesAndAdmission(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	var runs sync.WaitGroup
	_, err := f.local.PauseProjectExecution(f.owner, 1, "Operator")
	resourceOK(t, err)
	resourceOK(t, f.worker.schedule(ctx, &runs))
	rows, err := f.local.ListBuilds(tracking.PageRequest{})
	resourceOK(t, err)
	if len(rows.Items) != 0 {
		t.Fatalf("paused project admitted Build: %+v", rows)
	}
	_, err = f.local.EnableProjectExecution(f.owner, 2, "Operator")
	resourceOK(t, err)
	held, err := f.local.Reservations(f.cfg).Reserve(f.owner, f.task.ID, f.task.Revision)
	resourceOK(t, err)
	resourceOK(t, f.worker.schedule(ctx, &runs))
	_, err = f.local.Reservations(f.cfg).Release(f.owner, held.ID, held.Revision, "Fixture")
	resourceOK(t, err)
	f.worker.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing")
	resourceOK(t, f.worker.schedule(ctx, &runs))
	t.Setenv(f.spec.SCM.TokenEnv, "")
	resourceOK(t, f.worker.schedule(ctx, &runs))
	t.Setenv(f.spec.SCM.TokenEnv, "unrecognized-fixture-value")
	resourceOK(t, f.worker.schedule(ctx, &runs))
	inbox, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	if len(inbox.Items) != 2 {
		t.Fatalf("expected provider and credential prerequisite notices, got %+v", inbox)
	}
	_, err = f.local.Reservations(f.cfg).ActiveForTask(f.owner, f.task.ID)
	resourceError(t, err, tracking.ErrNotFound)
	t.Setenv(f.spec.SCM.TokenEnv, testBuildToken)
	resources, err := f.worker.runner.artifacts.GetArtifactVersion(f.owner, f.task.ID, f.task.Plan.ArtifactID, f.task.Plan.Version)
	resourceOK(t, err)
	if resources.Size == 0 || !bytes.Equal([]byte(f.task.OriginalReport), []byte("Original approved scope")) {
		t.Fatalf("prerequisite troubleshooting changed reviewed evidence: %+v", resources)
	}
}

func TestBuildPreparedRecoveryRecordsNoLaunch(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx := t.Context()
	resourceOK(t, f.local.RecoverInterruptedExecutions(ctx))
	resourceOK(t, f.worker.reconcile(ctx))
	current, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	if current.Status != tracking.StatusFailed || current.Revision != f.task.Revision+2 {
		t.Fatalf("prepared recovery did not retain Build revision budget: %+v", current)
	}
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	if row.Outcome != tracking.BuildFailed {
		t.Fatalf("prepared restart did not record failure: %+v", row)
	}
	if _, err := f.worker.runner.Get(f.owner, run.ID); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("prepared restart fabricated an execution: %v", err)
	}
	value := []byte(`{"invalid":true}`)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.builds", Key: string(run.ID), Value: value}},
		[]store.NewEvent{{Namespace: "fixture", Data: value}}))
	resourceError(t, f.worker.reconcile(ctx), store.ErrCorrupt)
}

func waitBuildMarker(t *testing.T, marker string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_, err := os.Stat(marker)
		if err == nil {
			return
		}
		resourceError(t, err, os.ErrNotExist)
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Build process did not start")
}

func TestBuildMaterializesExactNetChanges(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx := t.Context()
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceOK(t, err)
	defer git.close()
	resourceOK(t, os.Rename(filepath.Join(bundle.Worktree, "payload"), filepath.Join(bundle.Worktree, "renamed file")))
	resourceOK(t, os.Symlink("/unreachable-if-followed", filepath.Join(bundle.Worktree, ":literal")))
	report := buildReport{Paths: []string{":literal", "payload", "renamed file"}}
	stopped := time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC)
	head, tree, err := f.worker.buildTree(ctx, run, row, report, git, stopped)
	resourceOK(t, err)
	again, sameTree, err := f.worker.buildTree(ctx, run, row, report, git, stopped)
	resourceOK(t, err)
	if again != head || sameTree != tree {
		t.Fatal("identical workspace and process stop receipt produced different commits")
	}
	symlink := fixtureGit(t, f.repo, "show", head+"::literal")
	contents := fixtureGit(t, f.repo, "show", head+":renamed file")
	if symlink != "/unreachable-if-followed" || contents != "committed payload" ||
		fixtureGit(t, f.repo, "ls-tree", "--name-only", head) != ":literal\nrenamed file" ||
		fixtureGit(t, f.repo, "rev-parse", head+"^{tree}") != tree {
		t.Fatalf("materialized wrong tree: %q %q", symlink, contents)
	}
	if fixtureGit(t, bundle.Worktree, "rev-parse", "HEAD") != f.commit {
		t.Fatal("materialization changed the assigned worktree's HEAD")
	}
	row.Candidate.Head = head
	fixtureGit(t, f.repo, "push", f.remote, f.commit+":refs/heads/"+row.Branch)
	resourceError(t, git.push(ctx, row), errBuildGit)
	observed, err := git.tip(ctx, row.Branch)
	resourceOK(t, err)
	if observed != f.commit {
		t.Fatalf("expected-absent lease rewrote a pre-existing ref: %s", observed)
	}
}

func TestBuildCanceledPreparationAndPausedClaim(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	resourceError(t, f.worker.beforeBuildLaunch(ctx, run, false, "fixture"), context.Canceled)
	_, err := f.local.PauseProjectExecution(f.owner, 1, "Operator")
	resourceOK(t, err)
	resourceOK(t, f.worker.beforeBuildLaunch(t.Context(), run, false, "fixture"))
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	current, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	if row.Outcome != tracking.BuildDeferred || current.Status != tracking.StatusQueued || current.Revision != f.task.Revision {
		t.Fatalf("pause consumed the Build release: %+v %+v", row, current)
	}
	_, err = f.local.Reservations(f.cfg).ActiveForTask(f.owner, f.task.ID)
	resourceError(t, err, tracking.ErrNotFound)
}

func TestBuildSplitUsesPinnedParentPlanAndDependencyProof(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	local := f.local
	ctx := t.Context()
	create := func(title string) tracking.Task {
		t.Helper()
		task, err := local.CreateTask(f.owner, tracking.NewTask{Title: title, OriginalReport: title})
		resourceOK(t, err)
		return task
	}
	parent, prerequisite := create("Shared scope"), create("Prerequisite")
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		var err error
		parent, err = local.TransitionTask(f.owner, parent.ID, parent.Revision, step, parent.PR)
		resourceOK(t, err)
	}
	draft := tracking.ArtifactDraft{Title: "Reviewed plan", Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Human"}}
	shared, err := f.worker.runner.artifacts.CreateArtifact(f.owner, parent.ID, draft, strings.NewReader("ORIGINAL PINNED PARENT PLAN"))
	resourceOK(t, err)
	split, err := local.SplitTask(f.owner, tracking.SplitInput{ChildID: tracking.TaskID(strings.Repeat("c", 32)),
		Scope: "ORIGINAL IMPLEMENTATION CHILD SCOPE", SplitOrigin: tracking.SplitOrigin{ParentID: parent.ID,
			ParentRevision: parent.Revision, SharedPlan: tracking.PlanVersion{ArtifactID: shared.ID, Version: shared.Version}, Title: "Implementation child", Actor: "Human"}})
	resourceOK(t, err)
	child := split.Task
	resourceOK(t, local.AddDependency(f.owner, child.ID, prerequisite.ID))
	plan, err := f.worker.runner.artifacts.CreateArtifact(f.owner, child.ID, draft, strings.NewReader("APPROVED CHILD PLAN"))
	resourceOK(t, err)
	graph, generation, err := local.GetReviewedTaskRelationships(f.owner, child.ID)
	resourceOK(t, err)
	graphRevision := graph.ReviewRevision(f.owner, child.ID, generation)
	child, _, err = local.RecordHumanDecisionWithSource(f.owner, child.ID, child.Revision, tracking.DecisionInput{
		Action: tracking.Release, Actor: "Human", Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version},
		Review: tracking.ReleaseReview{SourceCommit: f.commit, GraphRevision: graphRevision}}, f.spec.Repository)
	resourceOK(t, err)
	_, err = f.worker.runner.artifacts.AppendArtifact(f.owner, parent.ID, shared.ID, draft, strings.NewReader("MUTABLE PARENT REVISION"))
	resourceOK(t, err)
	child, err = local.UpdateTask(f.owner, child.ID, child.Revision, tracking.TaskDraft{
		Title: child.Title, Description: "MUTABLE CHILD DESCRIPTION", Priority: child.Priority})
	resourceOK(t, err)
	spec := f.spec
	spec.GraphRevision, spec.Split = graphRevision, child.Split
	prompt, err := f.worker.buildPrompt(ctx, child, spec, testBuildToken)
	resourceOK(t, err)
	for _, text := range []string{"ORIGINAL PINNED PARENT PLAN", "ORIGINAL IMPLEMENTATION CHILD SCOPE", "APPROVED CHILD PLAN"} {
		if !strings.Contains(prompt, text) {
			t.Fatalf("Build prompt omitted immutable %q", text)
		}
	}
	if strings.Contains(prompt, "MUTABLE") {
		t.Fatal("later mutable parent or child content reached approved scope")
	}
	unavailable := child
	unavailable.Split.SharedPlan.Version = 777
	_, err = f.worker.buildPrompt(ctx, unavailable, spec, testBuildToken)
	resourceError(t, err, tracking.ErrNotFound)

	ledger := local.Reservations(f.cfg)
	_, err = ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
	resourceOK(t, err)
	claim, ok, err := ledger.SelectBuild(f.owner, nil, func(tracking.Task) error {
		t.Fatal("aggregate or dependency-blocked Build reached preparation")
		return nil
	})
	resourceOK(t, err)
	if ok || claim.ID != "" {
		t.Fatalf("reserved a Build without dependency proof: %+v", claim)
	}
	proofs := func(owner project.ID, prerequisiteID tracking.TaskID, get func(string, string) ([]byte, error)) (tracking.DependencyProof, error) {
		record, err := get("fixture.delivery", string(prerequisiteID))
		if err == nil && string(record) == "verified" {
			return tracking.DependencyProof{ProjectID: owner, PrerequisiteID: prerequisiteID}, nil
		}
		return tracking.DependencyProof{}, err
	}
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "fixture.delivery", Key: string(prerequisite.ID), Value: []byte("verified")}},
		[]store.NewEvent{{Namespace: "fixture.delivery"}}))
	claim, ok, err = ledger.SelectBuild(f.owner, proofs, func(selected tracking.Task) error {
		if selected.ID != child.ID {
			t.Fatalf("admission selected %s, want implementation child %s", selected.ID, child.ID)
		}
		return nil
	})
	resourceOK(t, err)
	if !ok {
		t.Fatal("proved dependent child was not admitted")
	}
	_, err = local.BindBuild(claim, spec)
	resourceOK(t, err)
}

func TestBuildPrerequisiteDiagnostics(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	check := func(settings config.Config, task tracking.Task, reason string) {
		t.Helper()
		_, err := f.worker.prepare(ctx, settings, f.spec.Route, task)
		var notice buildPrerequisite
		if !errors.As(err, &notice) || notice.reason != reason || notice.Error() != notice.message || notice.action == "" {
			t.Fatalf("prerequisite %q got %v", reason, err)
		}
	}
	noSCM, err := config.Load(filepath.Join(t.TempDir(), "absent"))
	resourceOK(t, err)
	check(noSCM, f.task, "scm")
	prior := f.task
	prior.PR = tracking.PRRevision{Identity: "unowned/example#1", Revision: f.commit}
	check(f.cfg, prior, "prior")
	missingPlan := f.task
	missingPlan.Plan.ArtifactID = tracking.ArtifactID(strings.Repeat("a", 32))
	check(f.cfg, missingPlan, "plan")
	invalidDecision := f.task
	invalidDecision.BuildDecisionVersion++
	_, err = f.worker.prepare(ctx, f.cfg, f.spec.Route, invalidDecision)
	resourceError(t, err, tracking.ErrNotFound)
	_, err = f.worker.buildPrompt(ctx, f.task, f.spec, "Reviewed plan bytes")
	resourceError(t, err, errBuildEvidence)
	_, err = f.worker.readBuildArtifact(ctx, f.task, f.task.ID, f.task.Plan, 1)
	resourceError(t, err, errBuildEvidence)
	settings := f.worker.cfg.ConfigFile
	resourceOK(t, os.WriteFile(settings, []byte("invalid"), 0600))
	resourceOK(t, f.worker.schedule(ctx, &sync.WaitGroup{}))
	_, err = os.Stat(f.spec.Repository.CommonDir)
	resourceOK(t, err)
	resourceOK(t, os.Rename(f.spec.Repository.CommonDir, f.spec.Repository.CommonDir+".temporarily-absent"))
	check(f.cfg, f.task, "source")
}

func TestBuildDiscardedClaimAndUnavailableGitStage(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	claim, err := f.local.Reservations(f.cfg).Reserve(f.owner, f.task.ID, f.task.Revision)
	resourceOK(t, err)
	badSpec := f.spec
	badSpec.GraphRevision = strings.Repeat("a", 64)
	resourceError(t, f.worker.start(ctx, &sync.WaitGroup{}, f.local.Reservations(f.cfg), claim,
		buildOffer{spec: badSpec}), tracking.ErrConflict)
	_, err = f.local.Reservations(f.cfg).ActiveForTask(f.owner, f.task.ID)
	resourceError(t, err, tracking.ErrNotFound)
	_, err = openBuildGit(ctx, filepath.Join(f.data, "absent"), f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceError(t, err, errBuildGit)
	badTransport := f.worker
	badTransport.cfg.BuildTransport.API = "http://example.invalid"
	_, err = badTransport.connectBuild(f.spec.SCM)
	if err == nil {
		t.Fatal("untrusted test transport unexpectedly constructed")
	}
	unavailable := f.spec
	unavailable.Repository.CommonDir = filepath.Join(f.data, "missing.git")
	_, err = openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, unavailable, testBuildToken)
	resourceError(t, err, errBuildGit)
}

func TestBuildRestartAfterBranchFenceRetainsPartialPublication(t *testing.T) {
	for _, scenario := range []string{"observed push", "missing Git credential", "changed binding", "missing original objects", "invalid report", "lost report artifact", "dispatch already fenced", "invalid final outcome", "canceled during recovery"} {
		t.Run(scenario, func(t *testing.T) {
			f := makeDaemonBuildFixture(t)
			run := f.bind(t)
			ctx := t.Context()
			bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			executable := nativeFixturePath(t, investigationCodexProbe+
				"printf 'updated payload\\n' > payload\nprintf '%s' "+codexShellLiteral(investigationCodexOutput(daemonBuildReport(f.commit)))+"\n")
			f.worker.cfg.nativeCodexPath = executable
			inv, err := f.worker.buildInvocation(ctx, f.spec.Route, "Reviewed Plan", testBuildToken)
			resourceOK(t, err)
			execution, err := f.worker.runner.Execute(ctx, f.owner, run.ID, run.Revision, inv, nil)
			resourceOK(t, err)
			if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessSucceeded {
				t.Fatalf("synthetic model did not finish: %+v", execution)
			}
			run.HarnessAdapter = execution.Adapter
			report, err := f.worker.readBuildReport(ctx, run, f.commit, bundle.Worktree, *execution.Completion)
			resourceOK(t, err)
			git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
			resourceOK(t, err)
			defer git.close()
			row, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			head, tree, err := f.worker.buildTree(ctx, run, row, report, git, execution.FinishedAt)
			resourceOK(t, err)
			body, err := json.Marshal(report)
			resourceOK(t, err)
			if scenario == "invalid report" {
				body = []byte("unreadable recorded report")
			}
			artifact, err := f.worker.runner.artifacts.WriteBuildEvidence(run, body)
			resourceOK(t, err)
			row.Candidate = tracking.BuildCandidate{Head: head, Tree: tree, Report: tracking.InboxArtifactRef{ID: artifact.ID, Version: artifact.Version}}
			resourceOK(t, f.local.FenceBuildPush(f.owner, run.ID, row.Candidate))
			resourceOK(t, git.push(ctx, row))
			switch scenario {
			case "missing Git credential":
				t.Setenv(f.spec.SCM.TokenEnv, "")
			case "changed binding":
				resourceOK(t, os.WriteFile(f.worker.cfg.ConfigFile, []byte(`{"version":1}`), 0600))
			case "missing original objects":
				objects := filepath.Join(f.spec.Repository.CommonDir, "objects")
				resourceOK(t, os.Rename(objects, objects+".saved"))
				defer func() { resourceOK(t, os.Rename(objects+".saved", objects)) }()
			case "lost report artifact":
				directory := filepath.Join(f.data, "artifacts")
				resourceOK(t, os.Rename(directory, directory+".missing"))
				defer func() { resourceOK(t, os.Rename(directory+".missing", directory)) }()
			}
			var resumed bool
			switch scenario {
			case "canceled during recovery":
				barrier := filepath.Join(t.TempDir(), "git-lookup")
				bin := t.TempDir()
				realGit, err := exec.LookPath("git")
				resourceOK(t, err)
				script := "#!/bin/sh\nfor arg in \"$@\"; do if test \"$arg\" = ls-remote; then : > " +
					codexShellLiteral(barrier) + "; exec /bin/sleep 20; fi; done\nexec " + codexShellLiteral(realGit) + " \"$@\"\n"
				resourceOK(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700))
				t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
				recoveryCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				done := make(chan error, 1)
				listener := investigationFixtureListener(t)
				go func() { done <- serve(recoveryCtx, listener, f.resources, f.worker.cfg, f.db) }()
				waitBuildMarker(t, barrier)
				cancel()
				resourceOK(t, <-done)
				return

			case "dispatch already fenced":
				resourceOK(t, f.local.FenceBuildDraft(f.owner, run.ID))
				upstream, err := f.worker.connectBuild(f.spec.SCM)
				resourceOK(t, err)
				resourceOK(t, f.worker.finishBuildPublication(ctx, run, row, report, git, upstream,
					tracking.BuildResult{Outcome: tracking.BuildFailed, Message: "Fixture"}, false))
				resumed = true
			case "invalid final outcome":
				upstream, err := f.worker.connectBuild(f.spec.SCM)
				resourceOK(t, err)
				resourceError(t, f.worker.finishBuildPublication(ctx, run, row, report, git, upstream, tracking.BuildResult{}, true), tracking.ErrInvalid)
				return
			}
			if !resumed {
				err = f.worker.reconcile(ctx)
			}
			if scenario == "invalid report" {
				if err == nil {
					t.Fatal("reconciled structurally invalid evidence")
				}
				return
			}
			resourceOK(t, err)
			current, err := f.local.GetTask(f.owner, f.task.ID)
			resourceOK(t, err)
			got, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			if got.Outcome != tracking.BuildFailed || got.DraftFenced != resumed || got.Candidate != row.Candidate ||
				current.Status != tracking.StatusFailed || current.PR != (tracking.PRRevision{}) {
				t.Fatalf("stopped Build retried publication or lost its partial journal: %+v %+v", current, got)
			}
			if scenario == "observed push" && (!got.BranchObserved || got.BranchHead != head) {
				t.Fatalf("observed branch head not preserved: %+v", got)
			}
			if fixtureGit(t, f.remote, "rev-parse", "refs/heads/"+row.Branch) != head {
				t.Fatal("recovery rewrote the existing branch")
			}
			if scenario == "lost report artifact" {
				if err := f.worker.recordBuildPublication(ctx, f.owner, run.ID); err == nil {
					t.Fatal("receipt accepted a missing artifact directory")
				}
			}
			if scenario == "observed push" {
				resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.runs." + string(f.owner), Key: string(run.ID), Value: []byte("damaged")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				resourceError(t, f.worker.recordBuildPublication(ctx, f.owner, run.ID), store.ErrCorrupt)
				resourceOK(t, f.worker.reconcile(ctx))
			}
		})
	}
}

func TestBuildCancellationOnlyReconcilesStoppedAttempt(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	marker := filepath.Join(t.TempDir(), "started")
	f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		"printf 'once' >> "+codexShellLiteral(marker)+"\n/bin/sleep 60\n")
	upstream, err := f.worker.connectBuild(f.spec.SCM)
	resourceOK(t, err)
	inv, err := f.worker.buildInvocation(ctx, f.spec.Route, "Approved plan", testBuildToken)
	resourceOK(t, err)
	done := make(chan error, 1)
	go func() {
		done <- f.worker.execute(ctx, run, buildOffer{spec: f.spec, invocation: inv, connection: upstream})
	}()
	waitBuildMarker(t, marker)
	cancel()
	resourceError(t, <-done, context.Canceled)
	execution, err := f.worker.runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
	resourceOK(t, f.worker.reconcile(t.Context()))
	content, err := os.ReadFile(marker)
	resourceOK(t, err)
	if string(content) != "once" {
		t.Fatal("canceled Build was launched again")
	}
	current, err := f.local.GetTask(f.owner, f.task.ID)
	resourceOK(t, err)
	if execution.CapacityReleased && current.Status != tracking.StatusFailed ||
		!execution.CapacityReleased && current.Status != tracking.StatusRunning {
		t.Fatalf("recovery ignored actual process proof: %+v %+v", execution, current)
	}
}

func TestBuildWorkerStoreFaultsRemainVisible(t *testing.T) {
	for _, scenario := range []string{"closed store", "control corrupt", "notice clock", "orphan build", "bad inbox", "missing Build row", "unavailable workspace root", "invalid invocation", "missing stop receipt", "missing run receipt", "completion artifact collision", "changed base after execution", "provider failed"} {
		t.Run(scenario, func(t *testing.T) {
			f := makeDaemonBuildFixture(t)
			ctx := t.Context()
			damage := func(namespace, key string) {
				t.Helper()
				resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte(`{"broken":true}`)}},
					[]store.NewEvent{{Namespace: "fixture.build_fault"}}))
			}
			switch scenario {
			case "closed store":
				resourceOK(t, f.db.Close())
				resourceError(t, f.worker.schedule(ctx, &sync.WaitGroup{}), store.ErrClosed)
				resourceError(t, f.worker.beforeBuildLaunch(ctx, tracking.Run{ProjectID: f.owner}, false, "fixture"), store.ErrClosed)
				stopCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
				f.worker.loop(stopCtx)
				return
			case "control corrupt", "notice clock":
				resourceOK(t, os.WriteFile(f.worker.cfg.ConfigFile, []byte("invalid"), 0600))
				if scenario == "control corrupt" {
					damage("project.execution", string(f.owner))
					resourceError(t, f.worker.schedule(ctx, &sync.WaitGroup{}), store.ErrCorrupt)
				} else {
					f.resources.local = tracking.NewLocal(f.db, func() time.Time { return time.Time{} })
					resourceError(t, f.worker.schedule(ctx, &sync.WaitGroup{}), tracking.ErrInvalid)
				}
				return
			case "orphan build":
				damage("execution.builds", "run_"+strings.Repeat("0", 32))
				err := serve(ctx, investigationFixtureListener(t), f.resources, f.worker.cfg, f.db)
				if err == nil || !strings.Contains(err.Error(), "reconcile daemon Build") {
					t.Fatalf("unexpected daemon startup outcome: %v", err)
				}
				return
			case "bad inbox":
				damage("execution.investigation_prerequisites", string(f.owner)+"/build/provider")
				f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"exit 1\n")
				resourceError(t, f.worker.schedule(ctx, &sync.WaitGroup{}), store.ErrCorrupt)
				return
			}
			upstream, err := f.worker.connectBuild(f.spec.SCM)
			resourceOK(t, err)
			f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
				"printf 'updated payload\\n' > payload\nprintf '%s' "+codexShellLiteral(investigationCodexOutput(daemonBuildReport(f.commit)))+"\n")
			invocation, err := f.worker.buildInvocation(ctx, f.spec.Route, "Approved fixture", testBuildToken)
			resourceOK(t, err)
			run := f.bind(t)
			row, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			switch scenario {
			case "missing Build row":
				run.ID = tracking.RunID("run_" + strings.Repeat("f", 32))
				resourceError(t, f.worker.execute(ctx, run, buildOffer{}), tracking.ErrNotFound)
				row.RunID = run.ID
				resourceError(t, f.worker.reconcileBuild(ctx, row), tracking.ErrNotFound)
				return
			case "unavailable workspace root":
				resourceOK(t, os.WriteFile(filepath.Join(f.data, workspaceDirectory), []byte("collision"), 0600))
			case "invalid invocation":
				invocation.Timeout = 0
			case "completion artifact collision":
				started := run
				started.HarnessAdapter = "codex"
				_, err := f.worker.runner.artifacts.WriteBuildEvidence(started, []byte("different result"))
				resourceOK(t, err)
			case "provider failed":
				f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"exit 2\n")
				invocation, err = f.worker.buildInvocation(ctx, f.spec.Route, "Approved fixture", testBuildToken)
				resourceOK(t, err)
			}
			if scenario == "missing stop receipt" || scenario == "missing run receipt" || scenario == "changed base after execution" {
				decode := invocation.Decode
				invocation.Decode = func(line []byte) harness.Event {
					event := decode(line)
					if event.Kind == harness.EventResult {
						switch scenario {
						case "missing stop receipt":
							damage("execution.harness."+string(f.owner), string(run.ID))
						case "missing run receipt":
							damage("execution.runs."+string(f.owner), string(run.ID))
						case "changed base after execution":
							fixtureGit(t, f.repo, "commit", "--allow-empty", "-m", "Remote changed after model launch")
							fixtureGit(t, f.repo, "push", f.remote, "HEAD:refs/heads/main")
						}
					}
					return event
				}
			}
			offer := buildOffer{spec: f.spec, invocation: invocation, connection: upstream}
			if scenario == "missing run receipt" {
				reservations := f.local.Reservations(f.cfg)
				claim, err := reservations.ActiveForTask(f.owner, f.task.ID)
				resourceOK(t, err)
				var attempts sync.WaitGroup
				resourceOK(t, f.worker.start(ctx, &attempts, reservations, claim, offer))
				attempts.Wait()
				_, err = f.local.GetRun(f.owner, run.ID)
				resourceError(t, err, store.ErrCorrupt)
				return
			}
			err = f.worker.execute(ctx, run, offer)
			switch scenario {
			case "missing stop receipt", "missing run receipt", "completion artifact collision":
				resourceError(t, err, store.ErrCorrupt)
			default:
				resourceOK(t, err)
			}
			if scenario == "missing stop receipt" {
				resourceError(t, f.worker.reconcileBuild(ctx, row), store.ErrCorrupt)
			}
		})
	}
}

func TestBuildUnsupportedConfiguredProviderAndDefaultEndpoint(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	f.worker.cfg.nativeClaudePath = filepath.Join(t.TempDir(), "missing-claude")
	_, err := f.worker.buildInvocation(t.Context(), config.Route{Harness: config.ClaudeCode}, "Reviewed Build", testBuildToken)
	if err == nil {
		t.Fatal("missing Claude was accepted")
	}
	f.worker.cfg.BuildTransport.API = ""
	connection, err := f.worker.connectBuild(f.spec.SCM)
	resourceOK(t, err)
	if connection.publisher.Scope().Endpoint != "https://api.github.com" {
		t.Fatalf("the production endpoint was not pinned: %+v", connection.publisher.Scope())
	}
}

func TestBuildGitFixedTransportAndBoundedEvidence(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	realGit, err := exec.LookPath("git")
	resourceOK(t, err)
	path := t.TempDir()
	script := filepath.Join(path, "git")
	write := func(command string) {
		t.Helper()
		resourceOK(t, os.WriteFile(script, []byte("#!/bin/sh\nset -eu\n"+command), 0700))
	}
	write("exit 2\n")
	t.Setenv("PATH", path)
	_, err = openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceError(t, err, errBuildGit)
	write("exec " + codexShellLiteral(realGit) + " \"$@\"\n")
	git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceOK(t, err)
	defer git.close()
	_, err = git.object(ctx, "rev-parse", "--show-object-format")
	resourceError(t, err, errBuildGit)

	credential := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testBuildToken))
	write("test \"$GIT_ALLOW_PROTOCOL\" = https\ntest \"$GIT_CONFIG_KEY_0\" = http.extraHeader\n" +
		"test \"$GIT_CONFIG_VALUE_0\" = " + codexShellLiteral(credential) + "\n" +
		"test -z \"${SHIPIT_BUILD_TOKEN_FIXTURE-}\"\nprintf 'malformed Git ref\\n'\n")
	git.local = false
	_, err = git.tip(ctx, "main")
	resourceError(t, err, errBuildGit)
	tip, err := git.command(ctx, "ls-remote")
	resourceOK(t, err)
	if string(tip) != "malformed Git ref\n" {
		t.Fatalf("sanitized HTTPS Git subprocess returned %q", tip)
	}
	write("exec " + codexShellLiteral(realGit) + " \"$@\"\n")
	git.local = true
	resourceError(t, git.fetchPrior(ctx, tracking.BuildPull{Branch: "absent", Head: f.commit}), errBuildGit)
	resourceError(t, git.fetchPrior(ctx, tracking.BuildPull{Branch: "main", Head: strings.Repeat("f", 40)}), errBuildGit)
}

func TestBuildGitRefusesUnsafeOrUnchangedWorktrees(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	ctx := t.Context()
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceOK(t, err)
	defer git.close()
	git.worktree = bundle.Worktree
	for _, paths := range [][]string{{"absent"}, {"payload"}} {
		_, _, err := git.materialize(ctx, row, buildReport{Paths: paths}, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
		resourceError(t, err, errBuildGit)
	}
	resourceOK(t, os.WriteFile(filepath.Join(bundle.Worktree, "payload"), []byte("modified"), 0600))
	tree := fixtureGit(t, f.repo, "rev-parse", f.commit+"^{tree}")
	unrelated := fixtureGit(t, f.repo, "commit-tree", tree, "-m", "Unexpected ancestry")
	withPrior := row
	withPrior.Prior.Head = unrelated
	_, _, err = git.materialize(ctx, withPrior, buildReport{Paths: []string{"payload"}}, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, errBuildGit)
	prior, _, err := git.materialize(ctx, row, buildReport{Paths: []string{"payload"}}, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceOK(t, err)
	withPrior.Prior.Head = prior
	_, _, err = git.materialize(ctx, withPrior, buildReport{Paths: []string{"payload"}}, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, errBuildGit)
	fixtureGit(t, bundle.Worktree, "update-index", "--skip-worktree", "payload")
	_, _, err = f.worker.buildTree(ctx, run, row, buildReport{Paths: []string{"payload"}}, git, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, errBuildGit)
	fixtureGit(t, bundle.Worktree, "update-index", "--no-skip-worktree", "payload")
	fixtureGit(t, f.repo, "config", "filter.fixture.clean", "cat")
	_, _, err = f.worker.buildTree(ctx, run, row, buildReport{Paths: []string{"payload"}}, git, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, errBuildGit)
}

func TestBuildPaginationAndCancellation(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run := f.bind(t)
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	for i := range tracking.MaxPageSize + 1 {
		owner := project.ID(fmt.Sprintf("%064x", i+1))
		_, err := f.local.CreateProject(owner, tracking.ProjectDraft{Name: "Paging fixture"})
		resourceOK(t, err)
		row.RunID = tracking.RunID(fmt.Sprintf("run_%032x", i+1))
		row.Branch = "shipit/" + string(row.RunID)
		row.Outcome = tracking.BuildDeferred
		value, err := json.Marshal(row)
		resourceOK(t, err)
		resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.builds", Key: string(row.RunID), Value: value}},
			[]store.NewEvent{{Namespace: "fixture.page"}}))
	}
	resourceOK(t, f.worker.schedule(t.Context(), &sync.WaitGroup{}))
	resourceOK(t, f.worker.reconcile(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	resourceError(t, f.worker.schedule(ctx, &sync.WaitGroup{}), context.Canceled)
	resourceError(t, f.worker.reconcile(ctx), context.Canceled)
}

func TestBuildPreflightVerifiesLegacyScopeAndRemoteSubject(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	binding, err := json.Marshal(f.spec.SCM)
	resourceOK(t, err)
	legacyOwner := project.ID(strings.Repeat("b", 64))
	_, err = f.local.CreateProject(legacyOwner, tracking.ProjectDraft{Name: "Legacy local"})
	resourceOK(t, err)
	task, err := f.local.CreateTask(legacyOwner, tracking.NewTask{Title: "Legacy", OriginalReport: "Legacy report"})
	resourceOK(t, err)
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task, err = f.local.TransitionTask(legacyOwner, task.ID, task.Revision, step, task.PR)
		resourceOK(t, err)
	}
	artifact, err := f.worker.runner.artifacts.CreateArtifact(legacyOwner, task.ID, tracking.ArtifactDraft{Title: "Plan",
		Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Fixture"}}, strings.NewReader("Legacy plan"))
	resourceOK(t, err)
	task, _, err = f.local.RecordHumanDecision(legacyOwner, task.ID, task.Revision, tracking.DecisionInput{
		Action: tracking.Release, Actor: "Fixture", Plan: tracking.PlanVersion{ArtifactID: artifact.ID, Version: 1}})
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(f.worker.cfg.ConfigFile, []byte(fmt.Sprintf(`{"version":1,"backend":"todoist","projects":{%q:{"build_scm":%s}}}`, legacyOwner, binding)), 0600))
	resourceOK(t, f.worker.schedule(ctx, &sync.WaitGroup{}))
	legacySettings, err := config.Load(f.worker.cfg.ConfigFile)
	resourceOK(t, err)
	for _, scenario := range []struct {
		cfg    config.Config
		route  config.Route
		task   tracking.Task
		reason string
	}{
		{legacySettings, f.spec.Route, task, "source"}, {f.cfg, config.Route{}, f.task, "route"},
	} {
		_, err := f.worker.prepare(ctx, scenario.cfg, scenario.route, scenario.task)
		var problem buildPrerequisite
		if !errors.As(err, &problem) || problem.reason != scenario.reason {
			t.Fatalf("expected %s, got %v", scenario.reason, err)
		}
	}
	run := f.bind(t)
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceOK(t, err)
	defer git.close()
	upstream, err := f.worker.connectBuild(f.spec.SCM)
	resourceOK(t, err)
	wrongBase := row
	wrongBase.BaseSHA = strings.Repeat("a", 40)
	resourceError(t, f.worker.checkBuildRemote(ctx, git, wrongBase, upstream), errBuildGit)
	fixtureGit(t, f.repo, "push", f.remote, f.commit+":refs/heads/"+row.Branch)
	resourceError(t, f.worker.checkBuildRemote(ctx, git, row, upstream), errBuildGit)
	row.Branch = "main"
	row.Prior = tracking.BuildPull{Branch: "main", Head: f.commit, ID: 40, Number: 7}
	if err := f.worker.checkBuildRemote(ctx, git, row, upstream); err == nil {
		t.Fatal("candidate reused the configured base ref as Build head")
	}
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.builds.latest", Key: string(f.owner) + "/" + string(f.task.ID), Value: []byte("damaged index")}}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = f.worker.prepare(ctx, f.cfg, f.spec.Route, f.task)
	resourceError(t, err, store.ErrCorrupt)
}

func TestBuildReportArtifactAndPrimarySessionProof(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	run := f.bind(t)
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	fixture := nativeFixturePath(t, investigationCodexProbe+"printf '%s' "+codexShellLiteral(investigationCodexOutput(daemonBuildReport(f.commit)))+"\n")
	f.worker.cfg.nativeCodexPath = fixture
	invocation, err := f.worker.buildInvocation(ctx, f.spec.Route, "Approved fixture", testBuildToken)
	resourceOK(t, err)
	execution, err := f.worker.runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	run.HarnessAdapter = execution.Adapter
	completion := *execution.Completion
	artifact := *completion.Stdout.Artifact
	artifact.Size++
	completion.Stdout.Artifact = &artifact
	_, err = f.worker.readBuildReport(ctx, run, f.commit, bundle.Worktree, completion)
	resourceError(t, err, errBuildEvidence)
	completion = *execution.Completion
	provider := *completion.Result
	provider.Continuation.SessionID = "01234567-890a-bcde-f012-3456789abcde"
	completion.Result = &provider
	_, err = f.worker.readBuildReport(ctx, run, f.commit, bundle.Worktree, completion)
	resourceError(t, err, errInvestigationEvidence)
	body, err := f.worker.runner.artifacts.AppendArtifact(f.owner, f.task.ID, f.task.Plan.ArtifactID, tracking.ArtifactDraft{
		Title: "Invalid UTF-8", Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Fixture"}}, bytes.NewReader([]byte{0xff}))
	resourceOK(t, err)
	task := f.task
	task.Plan.Version = body.Version
	if _, err := f.worker.buildPrompt(ctx, task, f.spec, testBuildToken); err == nil {
		t.Fatal("Build published an invalid UTF-8 plan to the native CLI")
	}
}

func TestBuildWorktreeValidationFaultsDoNotCreateCommit(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	run := f.bind(t)
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
	resourceOK(t, err)
	defer git.close()
	report := buildReport{Paths: []string{"payload"}}
	_, _, err = f.worker.buildTree(ctx, run, row, report, git, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, tracking.ErrNotFound)
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	marker := filepath.Join(bundle.Directory, workspaceMarker)
	original, err := os.ReadFile(marker)
	resourceOK(t, err)
	resourceOK(t, os.WriteFile(marker, []byte("foreign workspace"), 0600))
	_, _, err = f.worker.buildTree(ctx, run, row, report, git, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
	resourceError(t, err, ErrWorkspaceOwnership)
	resourceOK(t, os.WriteFile(marker, original, 0600))

	realGit, err := exec.LookPath("git")
	resourceOK(t, err)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	resourceOK(t, os.WriteFile(filepath.Join(bundle.Worktree, "payload"), []byte("modified"), 0600))
	for _, command := range []string{"ls-files", "status", "write-tree"} {
		wrapper := "#!/bin/sh\nfor arg in \"$@\"; do test \"$arg\" != " + codexShellLiteral(command) + " || exit 9; done\nexec " + codexShellLiteral(realGit) + " \"$@\"\n"
		resourceOK(t, os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0700))
		_, _, err = f.worker.buildTree(ctx, run, row, report, git, time.Date(2026, 9, 1, 15, 14, 13, 0, time.UTC))
		resourceError(t, err, errBuildGit)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	resourceError(t, f.worker.buildFenceFailure(cancelled, run, tracking.BuildResult{}, tracking.ErrConflict), context.Canceled)
	resourceError(t, f.worker.buildFenceFailure(ctx, run, tracking.BuildResult{}, store.ErrClosed), store.ErrClosed)
}

func TestBuildCleanupDoesNotOverwriteUnexpectedWorkspaceState(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	run := f.bind(t)
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	metadata, err := f.local.GetRunResources(f.owner, run.ID)
	resourceOK(t, err)
	realGit, err := exec.LookPath("git")
	resourceOK(t, err)
	root := t.TempDir()
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	head := filepath.Join(f.spec.Repository.CommonDir, "worktrees", metadata.Worktree.Name, "HEAD")
	workspace := workspace{bundle: metadata, owned: bundle, git: resourceGit{commonDir: f.spec.Repository.CommonDir}}
	fixtureGit(t, f.repo, "commit", "--allow-empty", "-m", "Published placeholder")
	final := fixtureGit(t, f.repo, "rev-parse", "HEAD")
	resourceOK(t, os.WriteFile(head, []byte("ref: refs/heads/fixture\n"), 0600))
	resourceError(t, workspace.preparePublishedBuildRemoval(ctx, metadata.Worktree, final), ErrWorkspaceOwnership)
	resourceOK(t, os.WriteFile(head, []byte(f.commit+"\n"), 0600))
	fixtureGit(t, f.repo, "config", "filter.fixture.clean", "cat")
	resourceError(t, workspace.preparePublishedBuildRemoval(ctx, metadata.Worktree, final), ErrWorkspaceFilters)
	fixtureGit(t, f.repo, "config", "--unset", "filter.fixture.clean")
	resourceOK(t, os.WriteFile(filepath.Join(bundle.Worktree, "payload"), []byte("unstaged persistent data"), 0600))
	fixtureGit(t, bundle.Worktree, "add", "payload")
	resourceError(t, workspace.preparePublishedBuildRemoval(ctx, metadata.Worktree, final), ErrWorkspaceDirty)
	fixtureGit(t, bundle.Worktree, "read-tree", "--reset", f.commit)
	wrapper := "#!/bin/sh\nfor arg in \"$@\"; do test \"$arg\" != update-ref || exit 9; done\nexec " + codexShellLiteral(realGit) + " \"$@\"\n"
	resourceOK(t, os.WriteFile(filepath.Join(root, "git"), []byte(wrapper), 0700))
	resourceError(t, workspace.preparePublishedBuildRemoval(ctx, metadata.Worktree, final), ErrWorkspaceGit)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.builds", Key: string(run.ID), Value: []byte("corrupt")}},
		[]store.NewEvent{{Namespace: "fixture.cleanup"}}))
	_, err = f.resources.removeWorkspace(ctx, workspace)
	resourceError(t, err, store.ErrCorrupt)
}

func TestBuildSchedulerRetainsFailedWorkerLaunch(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	ctx := t.Context()
	run := f.bind(t)
	connection, err := f.worker.connectBuild(f.spec.SCM)
	resourceOK(t, err)
	wrongData := f.resources.dataDir
	f.resources.dataDir = filepath.Join(wrongData, "missing directory")
	resourceOK(t, f.worker.execute(ctx, run, buildOffer{spec: f.spec, connection: connection}))
	f.resources.dataDir = wrongData
	resourceOK(t, f.worker.recordBuildPublication(ctx, f.owner, run.ID))
	row, err := f.local.GetBuild(f.owner, run.ID)
	resourceOK(t, err)
	if row.Outcome != tracking.BuildFailed {
		t.Fatalf("unavailable private Git stage did not leave failed receipt: %+v", row)
	}
}
